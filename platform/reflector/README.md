# bp-reflector: the copier of Secrets and ConfigMaps

`bp-reflector` runs [emberstack/reflector](https://github.com/emberstack/kubernetes-reflector),
unmodified, as one Pod. It copies a Secret or ConfigMap into the namespaces that its annotations
name, and keeps the copies equal to their source. In Catalyst it is part of the foundation
(bootstrap-kit slot 05a, [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md)): it brings the pull
login into every namespace, and an Organization's access file (`tenant-<slug>-kubeconfig`) to Flux.

## What it may change

It lists, watches, reads, creates, patches and deletes Secrets and ConfigMaps in all namespaces,
and lists and watches namespaces: nothing else (`chart/templates/copier-role.yaml`). Kubernetes
cannot narrow this by name: it applies no names to a creation or to a list over all namespaces, and
the copies' names are known only at run time. Two admission rules
(`chart/templates/copier-own-copies.yaml`) therefore judge each single write at the API server.

| The object that is there | How it is told apart | What the copier may do |
|---|---|---|
| Its own copy | `auto-reflects` (its mark) and `reflects` (the source) stand together, and the source is another object | Change it from that same source; delete it |
| A declared copy, not filled yet | `reflects` names the source, and the object has no content | Fill it once; the mark comes with the content. Delete it when it has the source's name and its namespace is outside the source's list |
| A claimed copy: content of its own | `reflects` names a source of the object's own name, and the mark is missing | Never write over it. Delete it when its namespace is outside the source's list |
| Anything else | No `reflects`, or it names the object itself, or it names a source of another name and the mark is missing | Nothing. The object stays as it is |

So nobody writes `reflects` on a Secret that has to stay: it says that the Secret is a copy, and the
copier removes a copy that its source does not permit. A refusal would cost more: it ends the
copier's handling of Secrets for every namespace.

The mark is proof because of the second rule: no other account can put it on an existing object or
change it. Anybody may create a new object that carries it, so a restore from a backup works.

A source whose list names its own namespace is never changed or deleted by the copier. A new list
leaves its own namespace out: `(?!(?:flux-system)$)[a-z][a-z0-9-]*`. An entry holds no comma, so
no `{m,n}` either.

**Leave the annotations of a live Secret alone.** The copier acts on every change of them, and
taking them off can end in the deletion of the Secret. Charts that own a live Secret set them
themselves. Nothing in this guide needs a hand on them.

## When a copy does not come

- An Organization names the case in its status: the condition `SecretCopiesInPlace` is `False` and
  names the Secret that another program made and the source whose copy is missing. The condition is
  absent when there is nothing to report. Find the program that made that Secret and give its
  Secret another name; the copy comes with the next watch session.
- For every other copy, compare the annotations `reflects` and `auto-reflects` of the Secret that
  is there with the table above. The copier passes over a Secret without `reflects` and says
  nothing; for one that claims to be a copy its log says `<namespace>/<name> is not a copy of this
  source that the copier made; it is not written over`.
- `Could not update <namespace>/<name>` with `Source ... does not permit it` in the log: a Secret
  there names a source in `reflects` whose list does not name that namespace. When it has the
  source's name, the copier removes it. Either the source's list has to name that namespace, or the
  program that declares the Secret has to stop declaring it.
- A refused deletion has no line in the log. The rule admits each deletion that such a claim causes,
  so none is expected; its sign is that no copy comes in any namespace until the next watch session.
- No value of a Secret is in the log, in the refusals or in the status. `chart/tests/copier-live`
  searches the log at its most talkative level, the health answers and the events for known values.

## Memory

The copier holds one full listing of all Secrets and ConfigMaps at the start of each watch session,
so the size of the installation sets its memory, not the number of copies. Measured:

| Secrets | Size as JSON | Steady use | With a limit of 128 MiB |
|---|---|---|---|
| 428 | 22.4 MB | 94 MiB | Ended for lack of memory |
| 809 (182 of them Helm releases) and 208 ConfigMaps | 43.7 MB | 95 MiB | Ended for lack of memory |

The chart requests 128 MiB and limits at 512 MiB. That limit is calculated from the larger row
(steady use plus one full listing, with about twice the room); more Secrets are not measured.
Helm release Secrets are the largest part, so look at the size as JSON before the count, and raise `reflector.resources.limits.memory` when the Pod ends with `OOMKilled`.

## Times that belong together

| Time | Value | Where |
|---|---|---|
| A watch session of the copier | 120 seconds | `reflector.configuration.watcher.timeout` |
| The signup waits for an Organization's access file | 5 minutes | `vclusterKubeconfigWaitTimeout`, `core/services/provisioning/handlers/handlers.go` |
| A declared copy may stand unfilled before the status names it | 5 minutes | `copyFillTime`, `core/controllers/organization/internal/controller/secret_copies.go` |

A new copy normally comes within seconds. When the copier's handling of Secrets has stopped, it
starts again with the next session. Two sessions must fit into the
wait of the signup; `chart/tests/copier-rights.sh` holds that.

## Tests

- `chart/tests/copier-rights.sh`: the role, the rules, the first-boot lists and the times, on a render.
- `core/cmd/cert-manager-dynadot-webhook/remotekeyscope/copier_own_copies_test.go`: what the rules
  admit and refuse.
- `chart/tests/copier-live/run.sh <work dir>`: the real program with these rights on an API server.
