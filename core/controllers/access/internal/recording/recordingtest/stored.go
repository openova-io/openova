package recordingtest

import (
	"context"
	"strings"

	"github.com/openova-io/openova/core/controllers/access/internal/recording"
)

// Stored is what the recorder wrote when it wrote the recording st holds now
// under prefix: every chunk of every stream, acknowledged.
func Stored(ctx context.Context, st recording.Store, prefix string) (map[string]recording.Stored, error) {
	objs, err := st.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	out := map[string]recording.Stored{}
	for _, o := range objs {
		name, _, ok := strings.Cut(strings.TrimPrefix(o.Key, prefix), "/")
		if !ok {
			continue
		}
		body, meta, err := st.Get(ctx, o.Key, o.VersionID)
		if err != nil {
			return nil, err
		}
		_ = body.Close()
		s := out[name]
		out[name] = recording.Stored{Chunks: s.Chunks + 1, Bytes: s.Bytes + o.Size, Chain: meta["chain"]}
	}
	return out, nil
}
