package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
	"github.com/openova-io/openova/products/vm-migration/internal/validate"
)

// maxDescribe is the most machines one describe reads.
const maxDescribe = 200

// describeData is the data describe writes to its result; the facts travel on
// the answer line of the standard output.
type describeData struct {
	Asked int `json:"asked"`
	Found int `json:"found"`
}

type describeOptions struct {
	sourceOptions
	vms []string
}

func (a *app) describeFlags(fs *flag.FlagSet) func() (command, error) {
	o := describeOptions{}
	declareSource(fs, &o.sourceOptions)
	var vms idFlag
	fs.Var(&vms, "vm", fmt.Sprintf("the identifier of a machine whose facts are reported (repeatable, at most %d)", maxDescribe))
	return func() (command, error) {
		if err := o.check(); err != nil {
			return nil, err
		}
		switch {
		case len(vms) == 0:
			return nil, errors.New("--vm is required")
		case len(vms) > maxDescribe:
			return nil, fmt.Errorf("%d machines are given, at most %d are read at once", len(vms), maxDescribe)
		}
		o.vms = vms
		return func(ctx context.Context, log io.Writer) result.Result { return describe(ctx, log, a.out, o) }, nil
	}
}

// describe reads the facts of the machines and prints them on the answer line;
// a machine the source does not hold is absent from the answer. It only reads
// the inventory.
func describe(ctx context.Context, log, out io.Writer, o describeOptions) result.Result {
	res := result.Result{}
	c, fail := o.signIn(ctx)
	if fail != nil {
		res.Error = fail
		return res
	}
	defer signOut(ctx, log, c)
	facts, err := c.Describe(ctx, o.vms)
	if err != nil {
		res.Error = failure(ctx, result.ReadFailed, err)
		return res
	}
	return answer(out, facts, describeData{Asked: len(o.vms), Found: len(facts)})
}

// answer prints the answer line of v and returns the result that reports it.
func answer(out io.Writer, v, data any) result.Result {
	res := result.Result{}
	line, err := validate.EncodeLine(v)
	if err == nil {
		_, err = fmt.Fprintln(out, line)
	}
	if err == nil {
		res.Data, err = json.Marshal(data)
	}
	if err != nil {
		res.Error = result.Fail(result.ReadFailed, "writing the answer: "+err.Error())
		return res
	}
	res.OK = true
	return res
}
