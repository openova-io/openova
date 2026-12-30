package main

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// maxList is the most machines one list-machines returns.
const maxList = 500

type listOptions struct {
	sourceOptions
	name  string
	limit int
}

// listData is the data list-machines writes to its result.
type listData struct {
	Machines int `json:"machines"`
}

func (a *app) listMachinesFlags(fs *flag.FlagSet) func() (command, error) {
	o := listOptions{}
	declareSource(fs, &o.sourceOptions)
	fs.StringVar(&o.name, "name", "", "the text the name of a machine holds, without regard to case; every machine when empty")
	fs.IntVar(&o.limit, "limit", 50, fmt.Sprintf("the most machines returned, 1 to %d", maxList))
	return func() (command, error) {
		if err := o.check(); err != nil {
			return nil, err
		}
		if o.limit < 1 || o.limit > maxList {
			return nil, fmt.Errorf("--limit must be 1 to %d", maxList)
		}
		return func(ctx context.Context, log io.Writer) result.Result { return listMachines(ctx, log, a.out, o) }, nil
	}
}

// listMachines prints on the answer line the machines whose name holds the
// text. It only reads the inventory.
func listMachines(ctx context.Context, log, out io.Writer, o listOptions) result.Result {
	c, fail := o.signIn(ctx)
	if fail != nil {
		return result.Result{Error: fail}
	}
	defer signOut(ctx, log, c)
	machines, err := c.ListMachines(ctx, o.name, o.limit)
	if err != nil {
		return result.Result{Error: failure(ctx, result.ReadFailed, err)}
	}
	return answer(out, machines, listData{Machines: len(machines)})
}
