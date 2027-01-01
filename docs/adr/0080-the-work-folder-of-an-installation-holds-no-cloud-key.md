# ADR-0080 — The work folder of an installation holds no key of a cloud, and its state is encrypted with a key of its own

Status: Accepted
Date: 2027-01-01

Written by work package SEC-658.

## Context

- The parent makes an installation with OpenTofu in a work folder on its own disk. The folder stays as long as the record. OpenTofu writes three kinds of files there: the variables it is given, a saved plan and the state.
- The keys that somebody gives are kept in the parent's secret store until the work has ended (SEC-654). The folder outlives that.
- The Sovereign gets the folder as an archive at the hand-over. Since SEC-657 its cutover needs no key of a cloud in the archive's variables file.

## Decision

1. **The variables file leaves out the keys of a cloud and nothing else.** A key is each credential field that the cloud's profile marks secret, and the first cloud's `access_key`, which that profile shows to the user. The engine asks the adapter which variable carries each field, so no list of names is kept. The key pair of the object storage is always among them. What the Sovereign needs stays: the project, the regions, the bucket's name and region, the address and the TLS setting of the cloud's API, and every secret that is no key of a cloud.
2. **Each command of the engine gets the keys by its environment** (`TF_VAR_<name>`). They come from the request of the run. OpenTofu and its providers are the only programs that get them.
3. **The saved plan is removed when its run ends**, however it ends, and a plan that an interrupted run left is removed before the next one starts.
4. **OpenTofu encrypts the state and the plan** (`TF_ENCRYPTION`, AES-GCM with a key derived by PBKDF2). OpenTofu reads and writes no unencrypted one. A state that a run finds unencrypted, in the folder or in the folder of a bootstrap unit, a backup or an `errored.tfstate` included, is encrypted in the same form before the first command, so it also holds when that run fails. Each such file is opened again before it takes the place of the other, so no state is lost.
5. **The state's own key lives in the parent's secret store**, in the entry `install-keys-<deployment id>-state` beside the kept keys. It is 32 random bytes, made at the first run, one for all folders of a deployment, and it goes with the last of these folders. While an encrypted state stands and the store holds no key for it, no new key is made and the run stops with that sentence.
6. **Without the secret store no OpenTofu command runs, also not in a wipe.** It is refused before the first command and before any file is changed. What such a wipe still removes is what each adapter does when its destroy fails: on AWS the machines and the scaling groups of node pools with bounds and nothing else, on Hetzner, on Huawei and on a local engine what is listed for the deployment, on a given server the cluster. Its result names the destroy that did not run, the record stays, and the wipe can be asked for again.
7. **The archive for the Sovereign is opened by the parent.** At the hand-over it reads the state with the key from the store and sends it opened over the same authenticated call as before; the Sovereign seals it in its own secret store. The variables file in the archive of a folder that this engine has run holds no key of a cloud. The state in it can repeat what the run was given: the Sovereign needs the state, and this record asks nothing else of it. The state's key never leaves the parent. A state that cannot be opened stops the sending, which is tried again.
8. **A wipe after the end of the work asks for the keys again, or uses the parent's own access.** The kept keys go when the installation is ready, adopted or released, and 24 hours after a failure. A wipe within those 24 hours finds them. Later the person who wipes gives them, as the wizard asks, or the parent's own access serves where the installation was made with it. A wipe runs with the keys of its request first.
9. **The folder says which key it was run with, by a print.** The file `cloud-access.json` holds a keyed hash (HMAC-SHA256, the value is the key) per part of the cloud's own key, so that the platform still tells whether two installations share a key and whether the key at hand is the one that made this installation. No key can be read from it.

## What a run finds in its folder

Before its first command each run brings the folder to this form: it takes a key variable out of the variables file, removes a saved plan and encrypts every state. A key variable found there serves a run that is given none; a key of the request always wins over it. A folder in which this engine has run nothing is as its last run left it, and so is its archive.

## Order of the releases

A release with SEC-657 is installed first on every Sovereign that is still to be handed over. An older Sovereign looks for the key in the archive and its cutover stops without it. This order is written here and in `docs/RUNBOOKS.md` 12.6; no program enforces it.

There is no way back to an older release once an installation has run with this one: the older engine cannot read an encrypted state, so it can neither retry nor destroy that installation. Before the release goes onto a parent, a backup of the parent's secret store is made and its restore is tested. The hosts that run the flight, pre-flight and drill scripts export `TF_VAR_huawei_access_key`, `TF_VAR_huawei_secret_key` and `TF_VAR_hcloud_token`.

## Patterns

- *Security:* least exposure: a key is in memory, in the environment of one command and in the secret store, each only while it is needed. Envelope: the state is sealed in the folder and its key is kept elsewhere.
- *Distributed:* the key is written to the store before the first encrypted state exists, so no state stands without its key. Consistency before availability: without the store no command starts.
- *Code:* the adapter stays the one place that knows the names of its variables.

## Alternatives rejected

| Alternative | Why not |
|---|---|
| Delete the folder after the installation | A second try, the hand-over and a wipe need the state. |
| One state key for all installations | One value would open every state, and it could never go. |
| Keep the state in the secret store | One entry takes less than 1 MiB, and OpenTofu would need a backend of our own. |
| Encrypt the disk only | It protects the disk, not the files in the running Pod. |
| Let OpenTofu accept an unencrypted state once (`fallback`) | It writes the state anew only when something changes, and never the copies beside it. |
| Send the state's key with the archive | The Sovereign would hold a secret of the parent for no use; it seals the archive itself. |
| Take every secret out of the variables file | The Sovereign reads the others from the archive, and they are no keys of a cloud. |

## Consequences

- A tool that reads a kept variables document (the flight sweep, the pre-flight of a create and of a wipe) finds no key there. It takes the keys from the environment, as `TF_VAR_<name>`, and says so when they are missing.
- The check that an installed Sovereign plans no change asks the program `tfvars-regenerate` in the parent's Pod for the keys and for the state's key. It looks in the secret store, the record, the kept file and the parent's own access, in this order.
- Once the work has ended, an installation that was made with keys of its own can be checked that way only when they are given again.
- Losing the secret store loses the state of every installation whose folder still stands. Its backup covers the entries. Without the entry what the installation made is found only by the cloud's own list of what carries the deployment's label.
- A removal of the state's key that the store does not confirm is tried again while the process runs. A key that outlives its folder opens nothing.

## Not measured

No test makes OpenTofu write an `errored.tfstate`, the file it leaves when it cannot write its state: by its documentation the encryption covers it. One that stands unencrypted is encrypted by the next run, which a test shows.

## Shipped via

SEC-658: the engine, the archive, the commands and scripts that read a kept folder, and this record.
