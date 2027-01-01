package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/valkey-io/valkey-go"
)

// RateLimiter enforces per-IP request limits using a sliding window counter in Valkey.
type RateLimiter struct {
	client valkey.Client
	rpm    int // global requests per minute (per IP)
	// #3376 row-92: a tighter burst limit for the paths of triesVoucher. The
	// global per-minute rpm is far too lenient to stop redeem/checkout abuse
	// (120/min ≈ 2/s lets a 5-in-3s burst sail through), so these paths
	// additionally enforce redeemLimit requests per redeemWindowSec (per IP)
	// on a dedicated short-window key. redeemLimit <= 0 disables it.
	redeemLimit     int
	redeemWindowSec int
	trustedProxies  []*net.IPNet
}

// NewRateLimiter creates a RateLimiter with the given Valkey client, the global
// per-minute limit, and the voucher-redeem burst limit (redeemLimit requests
// per redeemWindowSec). A redeemLimit <= 0 disables the redeem-specific burst
// limit (the global rpm still applies).
func NewRateLimiter(client valkey.Client, rpm, redeemLimit, redeemWindowSec int, trustedProxies []*net.IPNet) *RateLimiter {
	return &RateLimiter{client: client, rpm: rpm, redeemLimit: redeemLimit, redeemWindowSec: redeemWindowSec, trustedProxies: trustedProxies}
}

// countScript counts one request and gives the count its end in the same step,
// also to a count that was left without one, so no count of a caller stays for
// ever. KEYS: the count. ARGV: its life in seconds.
const countScript = `
local n = redis.call('INCR', KEYS[1])
if redis.call('TTL', KEYS[1]) < 0 then redis.call('EXPIRE', KEYS[1], ARGV[1]) end
return n
`

// count adds one request to key, which ends the given seconds after its first.
func (rl *RateLimiter) count(ctx context.Context, key string, seconds int) (int64, error) {
	return rl.client.Do(ctx, rl.client.B().Eval().Script(countScript).Numkeys(1).
		Key(key).Arg(strconv.Itoa(seconds)).Build()).AsInt64()
}

// Middleware returns HTTP middleware that enforces the rate limit.
// If Valkey is unavailable, requests are allowed through (fail open).
func (rl *RateLimiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rl.client == nil {
			next.ServeHTTP(w, r)
			return
		}

		ip := clientIP(r, rl.trustedProxies)
		now := time.Now().UTC()
		minute := now.Format("2006-01-02T15:04")
		key := fmt.Sprintf("rl:%s:%s", ip, minute)

		ctx := context.Background()

		count, err := rl.count(ctx, key, 60)
		if err != nil {
			slog.Warn("rate limiter: valkey cannot count, allowing request", "error", err)
			next.ServeHTTP(w, r)
			return
		}

		if int(count) > rl.rpm {
			retryAfter := 60 - now.Second()
			if retryAfter < 1 {
				retryAfter = 1
			}
			// #5634: the standard header too, not only the body — it is what an
			// intermediary would send and what a generic client reads.
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			respond.JSON(w, http.StatusTooManyRequests, map[string]any{
				"error":       "rate limit exceeded",
				"retry_after": retryAfter,
			})
			return
		}

		// #3376 row-92: a stricter burst limit where a voucher code is tried.
		// The global per-minute rpm above is too lenient to stop a >5-in-a-few-
		// seconds redeem/checkout flood (it sails under 120/min); enforce
		// redeemLimit per redeemWindowSec on one dedicated short-window key
		// for all these paths, so a single legitimate redeem is unaffected but a
		// rapid retry storm trips a 429.
		if rl.redeemLimit > 0 && triesVoucher(r.URL.Path) {
			win := rl.redeemWindowSec
			if win <= 0 {
				win = 10
			}
			bucket := now.Unix() / int64(win)
			rkey := fmt.Sprintf("rl:redeem:%s:%d", ip, bucket)
			if rcount, rerr := rl.count(ctx, rkey, win); rerr == nil {
				if int(rcount) > rl.redeemLimit {
					w.Header().Set("Retry-After", strconv.Itoa(win))
					respond.JSON(w, http.StatusTooManyRequests, map[string]any{
						"error":       "too many redeem attempts — please wait a few seconds and try again",
						"retry_after": win,
					})
					return
				}
			}
		}

		next.ServeHTTP(w, r)
	})
}

// triesVoucher: billing answers at p, a canonical path, whether a voucher code
// is good: the check of a code, and the order, which takes one with it and has
// two names.
func triesVoucher(p string) bool {
	return strings.HasPrefix(p, "/api/billing/vouchers/redeem") ||
		strings.HasPrefix(p, "/api/billing/checkout") ||
		strings.HasPrefix(p, "/api/billing/purchase")
}

// parseTrustedProxies parses a comma-separated list of CIDRs into net.IPNet slices.
// Invalid entries are logged and skipped. Empty input returns nil (no trusted proxies).
func parseTrustedProxies(csv string) []*net.IPNet {
	if strings.TrimSpace(csv) == "" {
		return nil
	}
	var nets []*net.IPNet
	for _, raw := range strings.Split(csv, ",") {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		// Allow bare IPs by appending the host-mask.
		if !strings.Contains(entry, "/") {
			if ip := net.ParseIP(entry); ip != nil {
				if ip.To4() != nil {
					entry += "/32"
				} else {
					entry += "/128"
				}
			}
		}
		_, n, err := net.ParseCIDR(entry)
		if err != nil {
			slog.Warn("trusted proxy: ignoring invalid CIDR", "entry", raw, "error", err)
			continue
		}
		nets = append(nets, n)
	}
	return nets
}

// isTrustedProxy reports whether the given IP is inside any trusted-proxy CIDR.
func isTrustedProxy(ip net.IP, trusted []*net.IPNet) bool {
	if ip == nil {
		return false
	}
	for _, n := range trusted {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// remoteIP returns the IP portion of r.RemoteAddr, or an empty string if it
// cannot be parsed.
func remoteIP(r *http.Request) net.IP {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return net.ParseIP(host)
}

// clientIP returns the address the caller of r is counted under.
//
// One proxy stands before this service: the Envoy of the platform's Gateway.
// It appends the address it saw to whatever X-Forwarded-For the caller sent and
// passes every other header on, so the last entry of X-Forwarded-For is the
// only word about the caller that is not the caller's own. It is read when the
// direct peer is a trusted proxy, and nothing else is read ever: not
// X-Real-IP, which that proxy does not write, and no entry further left. An
// address of the trusted ranges in the last place is a caller too, a Pod that
// came through the public name, and is counted as itself.
func clientIP(r *http.Request, trustedProxies []*net.IPNet) string {
	peer := remoteIP(r)
	if peer == nil {
		return r.RemoteAddr
	}
	if isTrustedProxy(peer, trustedProxies) {
		if lines := r.Header.Values("X-Forwarded-For"); len(lines) > 0 {
			last := lines[len(lines)-1]
			if ip := net.ParseIP(strings.TrimSpace(last[strings.LastIndexByte(last, ',')+1:])); ip != nil {
				return ip.String()
			}
		}
	}
	return peer.String()
}
