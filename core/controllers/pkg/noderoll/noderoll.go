// Package noderoll holds the two names by which a roll of the disk driver's node
// Pods (sovereign-ops roll-storage-nodes, ADR-0060) is known to others. The
// roll writes them; Continuum reads them to tell a node the roll empties from a
// hold of the reboot agent's lock, under which no node is emptied.
package noderoll

const (
	// Mark is the annotation of a node a roll has cordoned; its value is the
	// holder of the reboot agent's lock while that roll lives.
	Mark = "catalyst.openova.io/storage-roll"
	// HolderPrefix begins the holder id of every roll.
	HolderPrefix = "storage-roll/"
)
