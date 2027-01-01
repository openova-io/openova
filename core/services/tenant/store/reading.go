package store

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// ErrReadEnded says that the time of a read was over, or its caller gone,
// before the database had answered. It says nothing about what is stored: the
// record that was asked for may well be there.
var ErrReadEnded = errors.New("store: a read ended before the database had answered")

// untimed returns a context that is cancelled when ctx ends and names no
// deadline.
//
// The driver sends a deadline along with a query as maxTimeMS. When that time
// is over, the deployed document database stops the query and can answer with
// what it has found so far: with no document and without an error, which reads
// like "there is none". It can do so before the caller's own clock has run out,
// so asking that clock afterwards does not tell the two apart. A read that names
// no deadline gets only complete answers.
//
// It has to be a cancellation: the driver gives a read up at the end of a
// context that was cancelled, but leaves the end of a deadline to the socket,
// which here has none.
func untimed(ctx context.Context) (context.Context, context.CancelFunc) {
	free, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, cancel)
	return free, func() {
		stop()
		cancel()
	}
}

// Every read of this package goes through findOne, findAll, count and each.

// findOne returns the document that fulfils filter, nil when there is none.
func findOne[T any](ctx context.Context, from *mongo.Collection, filter bson.D) (*T, error) {
	free, cancel := untimed(ctx)
	defer cancel()
	var found T
	err := from.FindOne(free, filter).Decode(&found)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, unanswered(ctx, err)
	}
	return &found, nil
}

// findAll returns the documents that fulfil filter, an empty list when there is
// none.
func findAll[T any](ctx context.Context, from *mongo.Collection, filter bson.D,
	opts ...options.Lister[options.FindOptions]) ([]T, error) {
	free, cancel := untimed(ctx)
	defer cancel()
	cursor, err := from.Find(free, filter, opts...)
	if err != nil {
		return nil, unanswered(ctx, err)
	}
	found := []T{}
	if err := cursor.All(free, &found); err != nil {
		return nil, unanswered(ctx, err)
	}
	return found, nil
}

// count returns how many documents fulfil filter.
func count(ctx context.Context, from *mongo.Collection, filter bson.D) (int64, error) {
	free, cancel := untimed(ctx)
	defer cancel()
	n, err := from.CountDocuments(free, filter)
	if err != nil {
		return 0, unanswered(ctx, err)
	}
	return n, nil
}

// batchOf is how many documents each hands over at once, and batchBytes the size
// at which it hands over fewer.
const (
	batchOf    = 100
	batchBytes = 1 << 20
)

// each hands the documents that fulfil filter to do, some at a time, and holds
// no more than those. It asks for no order: to sort, the document database
// would load all of them.
func each(ctx context.Context, from *mongo.Collection, filter bson.D, do func([]bson.Raw) error) error {
	free, cancel := untimed(ctx)
	defer cancel()
	cursor, err := from.Find(free, filter, options.Find().SetBatchSize(batchOf))
	if err != nil {
		return unanswered(ctx, err)
	}
	defer func() { _ = cursor.Close(free) }()
	var some []bson.Raw
	size := 0
	for cursor.Next(free) {
		some = append(some, slices.Clone(cursor.Current))
		size += len(cursor.Current)
		if len(some) < batchOf && size < batchBytes {
			continue
		}
		if err := do(some); err != nil {
			return err
		}
		some, size = nil, 0
	}
	if err := cursor.Err(); err != nil {
		return unanswered(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return unanswered(ctx, err) // cut off between two documents
	}
	if len(some) == 0 {
		return nil
	}
	return do(some)
}

// unanswered marks the error of a read whose time ended as ErrReadEnded.
func unanswered(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		return err
	}
	return fmt.Errorf("%w: %w: %w", ErrReadEnded, ctx.Err(), err)
}
