#!/usr/bin/env bash
# use-release-writer.sh - `git push origin` in this checkout pushes with the release-writer deploy
# key, and a commit is signed with it; fetches keep the https remote. Run by .github/actions/use-release-writer. Needs
# RELEASE_WRITER_KEY (the private key), RUNNER_TEMP, GITHUB_REPOSITORY. Prints nothing.
set -euo pipefail
: "${RELEASE_WRITER_KEY:?RELEASE_WRITER_KEY is not set}"
: "${RUNNER_TEMP:?RUNNER_TEMP is not set}"
: "${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is not set}"
key="$RUNNER_TEMP/release-writer.key"
hosts="$RUNNER_TEMP/release-writer.known_hosts"
umask 077
printf '%s\n' "$RELEASE_WRITER_KEY" > "$key"
chmod 600 "$key"
# GitHub's published ed25519 host key (the field ssh_keys of https://api.github.com/meta).
printf '%s\n' 'github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl' > "$hosts"
git config core.sshCommand "ssh -i '$key' -o IdentitiesOnly=yes -o UserKnownHostsFile='$hosts' -o StrictHostKeyChecking=yes"
git remote set-url --push origin "git@github.com:${GITHUB_REPOSITORY}.git"
# FND-143: a commit that reaches main through the guard is signed with the same key; the guard
# (release-cut push-check) verifies it against .github/release-writer.allowed_signers of main.
git config gpg.format ssh
git config user.signingkey "$key"
# The commits the release writer makes need a committer: a runner has none. release-cut states the
# same name and e-mail for its own commits (releaseWriter, tools/guards/cmd/release-cut/main.go;
# its wiring_test.go holds the two equal), so a dry run without this step commits as well. The
# signature, not the name, is what the push check judges (as deploy-bump's default).
git config user.name "github-actions[bot]"
git config user.email "41898282+github-actions[bot]@users.noreply.github.com"
