package shipper

import "crypto/sha256"

// chainLabel starts the chain of every stream. The controller computes the
// same chain (core/controllers/access/internal/recording/chain.go); both sides
// test it against the same values.
const chainLabel = "openova-access-recording-v1\n"

// seed is the chain value before the first chunk of a stream.
func seed(sessionUID, stream string) [32]byte {
	return sha256.Sum256([]byte(chainLabel + sessionUID + "\n" + stream))
}

// next is the chain value after the chunk with the SHA-256 digest chunk.
func next(prev, chunk [32]byte) [32]byte {
	return sha256.Sum256(append(prev[:], chunk[:]...))
}

// Stream is what the controller took of one stream: the number of its chunks,
// their bytes and the chain value after the last one.
type Stream struct {
	Name   string `json:"name"`
	Chunks int64  `json:"chunks"`
	Bytes  int64  `json:"bytes"`
	Chain  string `json:"chain"`
}
