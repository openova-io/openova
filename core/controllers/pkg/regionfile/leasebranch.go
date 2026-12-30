package regionfile

// LeaseBranch is the branch of the repository that holds the leases. It is
// not the branch the Flux sources follow. A holder renews its lease several
// times a minute while a transition runs. A commit on the followed branch is a
// new revision of the source whatever file it changes, and a Kustomization
// with a dependsOn on another one of the same source runs only when that one
// has applied the newest revision: revisions that come faster than its retry
// (30 seconds) hold it back for as long as they come.
//
// The branch is made from main, so it starts with a copy of every file there.
// A lease on it counts only under the hand-over mark of its group on main.
const LeaseBranch = "continuum-leases"
