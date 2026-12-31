package controller

import "context"

// WriterHold is who holds the writer lease at one moment.
type WriterHold struct {
	// Region is the holder ("" = it cannot be named now). It is this region
	// only while this region's own hold lasts on its own clock.
	Region string
	// Term counts the holds of this region (0 while another one holds). A lease
	// that was lost and taken back is another term: in between, another region
	// may have acted.
	Term uint64
}

// gitUnknown is what a policy says while no region can be named.
const gitUnknown = "which region holds the writer lease is not known now"

// writerNow is who holds the writer lease now. Without one the hold is empty.
func (c *Controller) writerNow() WriterHold {
	if c.GitWriter == nil {
		return WriterHold{}
	}
	return c.GitWriter()
}

// write commits what a tick decided. With a writer lease it does so only while
// this region is still in the hold the decision was made in. The writer's Git
// server is another one after the lease has moved, so its compare-and-swap does
// not refuse a decision made on the files of before.
func (c *Controller) write(ctx context.Context, judged WriterHold, repo Repo, path string, data []byte, sha, msg string) error {
	if c.GitWriter != nil && (judged.Region != c.Region || c.GitWriter() != judged) {
		return ErrConflict
	}
	return c.Store.Write(ctx, repo, path, data, sha, msg)
}
