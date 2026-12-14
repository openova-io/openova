package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// unknownVLAN is the VLAN describe-refs reports for a network the source does
// not know.
const unknownVLAN = -1

// worstVLAN is the longest VLAN a network can report, for the size check.
const worstVLAN = 4095

// idFlag is a repeatable flag of identifiers, each given once.
type idFlag []string

func (f *idFlag) String() string { return strings.Join(*f, ",") }

func (f *idFlag) Set(s string) error {
	if s == "" {
		return errors.New("an identifier cannot be empty")
	}
	if slices.Contains(*f, s) {
		return fmt.Errorf("%q is given twice", s)
	}
	*f = append(*f, s)
	return nil
}

// refsData is the data of describe-refs.
type refsData struct {
	Networks   map[string]int  `json:"networks"`
	Datastores map[string]bool `json:"datastores"`
}

type refsOptions struct {
	sourceOptions
	networks   []string
	datastores []string
}

func (a *app) describeRefsFlags(fs *flag.FlagSet) func() (command, error) {
	o := refsOptions{}
	declareSource(fs, &o.sourceOptions)
	var networks, datastores idFlag
	fs.Var(&networks, "network", "the identifier of a network whose VLAN is reported, -1 when the source does not know it (repeatable)")
	fs.Var(&datastores, "datastore", "the identifier of a datastore whose existence is reported (repeatable)")
	return func() (command, error) {
		if err := o.check(); err != nil {
			return nil, err
		}
		o.networks, o.datastores = networks, datastores
		if err := refsFit(o.networks, o.datastores); err != nil {
			return nil, err
		}
		return func(ctx context.Context, log io.Writer) result.Result { return describeRefs(ctx, log, o) }, nil
	}
}

// refsFit refuses identifiers whose answer could not fit the result: the
// longest answer of each is tried.
func refsFit(networks, datastores []string) error {
	worst := refsData{Networks: map[string]int{}, Datastores: map[string]bool{}}
	for _, n := range networks {
		worst.Networks[n] = worstVLAN
	}
	for _, d := range datastores {
		worst.Datastores[d] = false
	}
	data, err := json.Marshal(worst)
	if err != nil {
		return err
	}
	if _, err := result.Encode(result.Result{Command: "describe-refs", OK: true, Seconds: 86400.999, Data: data}); err != nil {
		return fmt.Errorf("the %d networks and %d datastores given may not fit the result: %w", len(networks), len(datastores), err)
	}
	return nil
}

// describeRefs reports the VLAN of every network and whether every datastore
// exists.
func describeRefs(ctx context.Context, log io.Writer, o refsOptions) result.Result {
	res := result.Result{}
	c, fail := o.signIn(ctx)
	if fail != nil {
		res.Error = fail
		return res
	}
	defer signOut(ctx, log, c)
	d := refsData{Networks: map[string]int{}, Datastores: map[string]bool{}}
	for _, n := range o.networks {
		vlan, ok, err := c.NetworkVLAN(ctx, n)
		if err != nil {
			res.Error = failure(ctx, result.ReadFailed, err)
			return res
		}
		if !ok {
			vlan = unknownVLAN
		}
		d.Networks[n] = vlan
	}
	for _, s := range o.datastores {
		ok, err := c.DatastoreExists(ctx, s)
		if err != nil {
			res.Error = failure(ctx, result.ReadFailed, err)
			return res
		}
		d.Datastores[s] = ok
	}
	data, err := json.Marshal(d)
	if err != nil {
		res.Error = result.Fail(result.ReadFailed, err.Error())
		return res
	}
	res.Data = data
	res.OK = true
	return res
}
