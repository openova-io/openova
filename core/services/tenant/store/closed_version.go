package store

import (
	"context"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Every write of a record carries its version as a fencing token: version_key,
// "<id>|<version>", under a unique index. Before a change passes over the claim
// of version N, it closes N: it stores a row that holds that key. PostgreSQL
// checks the index in the statement that writes, so a write of version N which
// is still on its way is refused from then on, however late it arrives; and
// when it arrived first, the key is taken and N cannot be closed any more.
//
// A closed version stays for as long as its Organization: nobody can know when
// a late write no longer comes. There is one per change that never ended.

// closedVersion is such a row. It lies among the Organizations, because a
// unique index covers one collection; it has none of their fields.
type closedVersion struct {
	ID         string `bson:"_id"`
	VersionKey string `bson:"version_key"`
	ClosedFor  string `bson:"closed_for"` // the Organization's id
}

// organizationsOnly leaves the closed versions out of a search that names no
// field of an Organization.
var organizationsOnly = bson.D{{Key: "closed_for", Value: bson.D{{Key: "$exists", Value: false}}}}

func versionKey(id string, version int64) string { return fmt.Sprintf("%s|%d", id, version) }

// PrepareDatabase makes the database ready for its first Store (EnsureIndexes).
// It is asked by a service that holds only the Organizations of its store.
func PrepareDatabase(ctx context.Context, client *mongo.Client, dbName string) error {
	return New(client, dbName).EnsureIndexes(ctx)
}

// EnsureIndexes creates the index the versions rely on. It must succeed before
// the store is used. A record written before version_key is not in the index
// (sparse) until its next change.
func (s *Store) EnsureIndexes(ctx context.Context) error {
	_, err := s.tenants().Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "version_key", Value: 1}},
		Options: options.Index().SetName("uniq_version_key").SetUnique(true).SetSparse(true),
	})
	if err != nil {
		return fmt.Errorf("store: ensure the index of the versions: %w", err)
	}
	return nil
}

// closeVersion makes sure that nobody writes version n of the record any more.
// false: it has been written.
func (o *LockedOrganization) closeVersion(ctx context.Context, n int64) (bool, error) {
	if err := o.holds(o.id); err != nil {
		return false, err
	}
	key := versionKey(o.id, n)
	_, err := o.store.tenants().InsertOne(ctx, closedVersion{ID: key, VersionKey: key, ClosedFor: o.id})
	if mongo.IsDuplicateKeyError(err) {
		// Closed by an earlier change, or written.
		var closed *closedVersion
		closed, err = findOne[closedVersion](ctx, o.store.tenants(), bson.D{{Key: "_id", Value: key}})
		if err == nil && closed == nil {
			return false, nil
		}
	}
	if err != nil {
		return false, fmt.Errorf("store: close version %d of organization %s: %w", n, o.id, err)
	}
	return true, nil
}
