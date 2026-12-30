package main

import (
	"context"
	"fmt"
	"net/netip"
	"path/filepath"
	"strings"

	"github.com/fsnotify/fsnotify"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// configDataLink is the link the kubelet swaps when the mounted ConfigMap
// changes: it writes the new content into a new folder, points ..data_tmp at
// it and renames ..data_tmp onto ..data, so one swap is one event on ..data.
const configDataLink = "..data"

// watchConfig reports a change in the folder of the configuration file that
// touches the file itself or the ..data link of a mounted ConfigMap. Every
// other name in the folder (the timestamped folders, ..data_tmp) is dropped.
// A lost notification (the watcher's queue overflowed) is reported as a
// change too, so the agent reads the file again. The channel is closed when
// the context ends or the watcher stops.
func watchConfig(ctx context.Context, path string) (<-chan Event, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("watch the configuration: %w", err)
	}
	dir, base := filepath.Dir(path), filepath.Base(path)
	if err := w.Add(dir); err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("watch the folder %s: %w", dir, err)
	}
	out := make(chan Event)
	go func() {
		defer close(out)
		defer func() { _ = w.Close() }()
		for {
			var ev Event
			select {
			case <-ctx.Done():
				return
			case fe, ok := <-w.Events:
				if !ok {
					return
				}
				name := filepath.Base(fe.Name)
				if name != base && name != configDataLink {
					continue
				}
				if !fe.Has(fsnotify.Create | fsnotify.Write | fsnotify.Remove | fsnotify.Rename) {
					continue
				}
				ev = Event{Kind: EventConfig, Name: name}
			case err, ok := <-w.Errors:
				if !ok {
					return
				}
				ev = Event{Kind: EventConfig, Name: "the watcher: " + err.Error()}
			}
			select {
			case out <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// Watch merges the configuration's notifications with the kernel's: the
// netlink notifications of links, addresses and routes, and the IPv4 netconf
// notifications, which the kernel sends when net.ipv4.ip_forward changes (a
// netconf notification that leaves the setting as it was is dropped). When a
// source is lost (a netlink socket's buffer overflowed, the watcher stopped)
// the channel is closed: the agent then stops and its restart subscribes
// again and reconciles.
func (h netHost) Watch(ctx context.Context, configPath string) (<-chan Event, error) {
	ctx, cancel := context.WithCancel(ctx)
	config, err := watchConfig(ctx, configPath)
	if err != nil {
		cancel()
		return nil, err
	}
	links := make(chan netlink.LinkUpdate)
	addrs := make(chan netlink.AddrUpdate)
	routes := make(chan netlink.RouteUpdate)
	if err := netlink.LinkSubscribe(links, ctx.Done()); err != nil {
		cancel()
		return nil, fmt.Errorf("subscribe to the link notifications: %w", err)
	}
	if err := netlink.AddrSubscribe(addrs, ctx.Done()); err != nil {
		cancel()
		return nil, fmt.Errorf("subscribe to the address notifications: %w", err)
	}
	if err := netlink.RouteSubscribe(routes, ctx.Done()); err != nil {
		cancel()
		return nil, fmt.Errorf("subscribe to the route notifications: %w", err)
	}
	forwarding, err := h.watchForwarding(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	out := make(chan Event)
	go func() {
		defer cancel()
		defer close(out)
		for {
			var ev Event
			select {
			case <-ctx.Done():
				return
			case e, ok := <-config:
				if !ok {
					return
				}
				ev = e
			case u, ok := <-links:
				if !ok {
					return
				}
				a := u.Attrs()
				ev = Event{Kind: EventLink, Name: a.Name, LinkIndex: a.Index}
			case u, ok := <-addrs:
				if !ok {
					return
				}
				ev = Event{Kind: EventAddress, LinkIndex: u.LinkIndex}
				if addr, ok := netip.AddrFromSlice(u.LinkAddress.IP); ok {
					ev.Addr = addr.Unmap()
				}
			case u, ok := <-routes:
				if !ok {
					return
				}
				ev = Event{Kind: EventRoute, LinkIndex: u.LinkIndex}
			case _, ok := <-forwarding:
				if !ok {
					return
				}
				ev = Event{Kind: EventForwarding, Name: ipForward}
			}
			select {
			case out <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// watchForwarding reports a change of net.ipv4.ip_forward. The kernel sends
// an IPv4 netconf notification when the setting changes, and also when a link
// is added; each notification reads the setting and only a changed value is
// reported.
func (h netHost) watchForwarding(ctx context.Context) (<-chan struct{}, error) {
	s, err := nl.Subscribe(unix.NETLINK_ROUTE, unix.RTNLGRP_IPV4_NETCONF)
	if err != nil {
		return nil, fmt.Errorf("subscribe to the netconf notifications: %w", err)
	}
	last, err := h.ReadSysctl(ipForward)
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("read %s: %w", ipForward, err)
	}
	go func() {
		<-ctx.Done()
		s.Close()
	}()
	out := make(chan struct{})
	go func() {
		defer close(out)
		for {
			msgs, _, err := s.Receive()
			if err != nil {
				return
			}
			netconf := false
			for _, m := range msgs {
				netconf = netconf || m.Header.Type == unix.RTM_NEWNETCONF
			}
			if !netconf {
				continue
			}
			v, err := h.ReadSysctl(ipForward)
			if err != nil {
				// The source is lost: the agent stops and its restart reads
				// the setting again.
				return
			}
			if strings.TrimSpace(v) == strings.TrimSpace(last) {
				continue
			}
			last = v
			select {
			case out <- struct{}{}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}
