# ADR-0055 — The agent models of a new Sovereign answer from the model gateway of its parent

Status: Accepted
Date: 2026-12-28

This record adds to [ADR-0030](0030-model-plane.md). The gateway, its aliases and its meter stay as decided there.

## Context

- A new Sovereign has a healthy model gateway and no model behind the aliases `agent-default` and `agent-fast`. Agents on it get no answer, and the gate check AIP-G05, which is required, fails.
- There were two ways to a model: the gateway of the parent through a virtual key issued at the creation (AIP-321), or a back end of the Sovereign's own whose sign-in a person adds after the installation. Neither was decided, and the comment in the check still called the failure expected.
- The first way was built and never switched on. No kit key opened the route on the parent, and nothing gave the parent's catalyst-api the address it issues the keys for.

## Decision

1. **The way of a new Sovereign is its parent's gateway.** The parent issues it one virtual key at its creation. The first boot hands the key to the Sovereign's OpenBao, and the back end `upstream` serves the aliases of the back end `simulation` under their own names. No step by a person follows.
2. **One kit key of the parent switches the offer:** `MODEL_PLANE_OFFER`, `false` by default. It opens the route `https://models.<parent fqdn>` in slot 81 and gives catalyst-api that address in slot 13. One key sets both, because a virtual key without a route is of no use and a route without virtual keys admits nobody. A parent of several regions sets it in every region: the name answers in each of them, and a region without a gateway sends its requests to the primary region's.
3. **The offer is off by default** because it opens a public name and lets other Sovereigns use the parent's models. The owner of the parent decides that once, and every Sovereign created after it is served.
4. **A back end of the Sovereign's own stays possible** and may replace the parent later. It is not what a new installation relies on.
5. **AIP-G05 stays required and says so.** Where the parent offers nothing and no back end was added, the check fails. That failure is true and is not recorded as expected.

**Patterns.** One switch for one fact: the route and the address the keys are issued for come from the same key. Least privilege at a trust boundary: one key per child, accepted only on the listener for children and only with the child's label, and revoked when the child is wiped, also while the offer is off. The call is synchronous; without the parent the agent models answer with an error and the rest of the Sovereign works.

**Why not a sign-in added later:** each installation would need a person before its first agent answers, and each Sovereign would keep one more long-lived credential.

## Consequences

- The parent needs a model that answers behind its own aliases. Its offer hands on what it has.
- The prompts and answers of the child's agents pass through the parent, whose meter counts them for that child. A Sovereign that must not have this is created by a parent without the offer, or gets a back end of its own.
- A Sovereign created before its parent offered the gateway has no key and does not get one by the switch.
- Turning the offer off closes the route for every child at once: their agent models stop answering. It does not revoke their keys: turned on again, it serves the children that still exist. The key of a child wiped in between is revoked by the wipe.
- The wipe of a child tries to revoke the key first, for a bounded time, and destroys the child's cloud whatever the answer. A key that could not be revoked is named by its id in the outcome of the wipe and in the deployment's record; the record stays and the parent tries again until the key is revoked. Whether a key exists is never read from the switch or from the files of a run: the key's name follows from the deployment's id, the wipe always asks the registry for it, and only the registry's own list that does not hold the name counts as "no key". A parent that is no Sovereign has no registry and is asked nothing.
- There is no limit of rate or spending per child. The meter counts the use of each child, it does not stop it.
- The cutover does not end this use of the parent. It ends when the Sovereign has a back end of its own.
