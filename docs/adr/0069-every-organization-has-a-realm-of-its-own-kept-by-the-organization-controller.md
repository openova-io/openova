# ADR-0069 — Every Organization has a Keycloak realm of its own, kept by the organization-controller

Status: Accepted
Date: 2026-12-27

## Context

- An application that a customer's Organization buys signs its users in with OpenID Connect. The application-controller hands
  the chart the realm and the issuer address of that Organization, and only when the Organization's status says that the
  realm is there. No component could make that true, so the application stayed closed.
- The organization-controller had a switch for "a realm per Organization". It was off, and switched on by hand it answered
  403 for every Organization: its service account lives in the `sovereign` realm, and Keycloak creates a realm only for a
  token of the `master` realm that carries the role `create-realm`.
- Where the call would have worked it made an empty realm, without a way to sign in, and reported it Ready.
- A second path lay in the sso-bridge. It holds the password of Keycloak's administrator and created the realms of a static
  list that nothing filled. It read nothing back, removed nothing, and the secret of its identity provider was computed from
  the Organization's name and stood in a ConfigMap.
- The sso-bridge registered applications in an Organization's realm with a token of the `sovereign` realm. Keycloak refuses
  such a token in every other realm.
- That second path made an account for whoever arrived from the Sovereign's sign-in, so that any user of the Sovereign could
  have entered any Organization's application.

## Decision

1. **Every Organization has one Keycloak realm, named by its slug.** The names of the platform's own realms and namespaces
   are refused where an Organization is made, and the controller never touches such a realm. The Sovereign's Keycloak holds it; no other identity
   store is added, and no application needs a Keycloak per customer. The realm keeps no password: its one way in is the identity provider
   `sovereign-broker`, which hands the sign-in to the `sovereign` realm. An Organization of kind `internal` gets the realm
   too, although its applications use the `sovereign` realm, so that there is one rule and no change of kind leaves a gap.
2. **The organization-controller is the one owner of that realm.** It makes, repairs and removes the realm, its groups,
   client scopes, sign-in flows, identity provider, the client of that provider in the `sovereign` realm, the accounts of
   the Organization's people, and the client with which applications are registered. No other component creates or removes a
   realm: the sso-bridge's realm path and the static list of the Keycloak chart are removed.
3. **Ready is what was read back.** A pass over the realm compares every piece with what is wanted and writes only what
   differs. The realm is Ready when a whole pass had nothing to write. A pass that wrote is followed by a second one, and a
   piece that still differs then is a failure that names it. The first creation and the repair of a later change are the same
   code. A failure is on the Organization's status. The applications of a realm that was never Ready stay closed. A realm
   that was read back once stays Ready when a later look at it fails, and its applications keep their sign-in: only a realm
   that turns out to be another administrator's, or a name of the platform's own, is closed.
4. **Only people of the Organization get in.** The controller keeps an account in the realm for each person of
   `spec.owners`, in the group of that person's role, and removes it when the person leaves the list. The first sign-in links
   the arriving identity to an account that is already there and never makes one; anybody else gets Keycloak's error page.
   Every pass compares the list with all accounts the controller made, not only with those in a group, and puts an account
   into its new group before it takes it out of the old one, so a pass that was cut short leaves nobody behind.
   The controller knows its accounts by a mark, the attribute `openova.organization`, which only an administrator of the realm
   can see or change. An account without the mark belongs to an application of the Organization, for example a bank's customer:
   it is never removed, never taken over, and never stays in a member group. One that holds the address of an owner is
   switched off, its link to the realm `sovereign` is removed and its sessions are ended, the offline ones too, at every
   pass: Keycloak would otherwise lead the owner's sign-in into it, and its holder would go on using it. The Organization
   settles whose account it is. After the first sign-in Keycloak goes by the link alone, whatever address either side has by
   then. So every pass also looks for the link of each owner's identity, not for the address only: it stands on the owner's
   own account or nowhere, and the owner's account is linked to nobody else. The owner's own account is also the one from
   before a change of the address, until the new one stands. A wrong one is removed and the sessions of that
   account are ended; the account stays on, because it does not hold the owner's address, or is the owner's.
   The realm itself carries the same mark. In a
   realm without it nothing tells a member from a customer, a member group least of all, because the earlier path put every
   new account into the viewers' group. There the controller marks only the accounts it makes, changes no other, reports how
   many it cannot judge, and is not Ready until a sovereign-admin has settled the realm: a wrong removal cannot be undone.
   A person is matched to an account by the verified address only. The provider `sovereign-broker` lets in only a sign-in whose
   address the realm `sovereign` holds as verified, and hands on no user name, so neither an address nobody proved nor a user
   name chosen elsewhere joins two people; every pass puts both rules back. A new account is in no group until a pass has
   judged it: a realm with the mark has no member group among its default groups.
   A company's own sign-in service in the realm `sovereign` makes no account and answers for no address. The person needs an
   account first, and the first company sign-in links it only after a proof: a mail to the account's address, or the account's
   own sign-in. The flow is `first broker login known account`; the controller and the administrator's route name it on every
   such service.
   A pass never locks an Organization out: with an empty list it removes nobody, and the last account of a member goes only
   once another owner has one. Both stand in the status, and the Organization is not Ready.
   What is refused to one person holds nobody else: removals run first, in every pass, and the refusal stands in the status.
   An e-mail address is what joins a person of the list to an account, so it has to be proven: in the `sovereign` realm and
   in the Organization's realm only an administrator can change it, and an account of the `sovereign` realm whose address is
   not verified is never taken for a person of the list. The Organization then is not Ready and its status names the address.
5. **The controller creates realms with the narrowest right Keycloak has.** The client `organization-realms` of the realm
   `master` has a service account with the one role `create-realm`. Keycloak gives the creator of a realm the administration
   of that realm and of no other. The controller therefore cannot touch the realm `master`, the realm `sovereign` by this
   client, or a realm that somebody else made: that answers 403, which the status says, and nothing is overwritten. The
   secret is generated in OpenBao and reaches the controller as a mounted file. It is a key to the realm of every
   Organization, because Keycloak makes the client the administrator of each realm it creates; only the controller reads it.
   The client asks for a lightweight access token: the roles stay in Keycloak, which looks them up at each call, and the
   token stays the same size however many Organizations there are.
6. **The sso-bridge registers applications with one client per realm.** The controller makes the confidential client
   `application-registrar` in each Organization's realm, with the roles to view the realm and to query, view and manage
   clients and with nothing about people. Its random secret is stored in OpenBao at a path that only the sso-bridge's service
   account reads. The regions of a Sovereign share one Keycloak and each has its own OpenBao and its own bridge, so the
   controller stores the secret in every region, in a peer's store with a role that may write that one kind of value. A
   peer that does not answer closes nobody's sign-in: the realm is Ready, its status names the region, and the controller
   tries again within ten minutes. The sso-bridge no longer holds the password of Keycloak's administrator.
7. **The end of an Organization is the end of its identities.** The finalizer `orgs.openova.io/per-org-realm` removes the
   realm with every account and session in it, then the provider's client in the `sovereign` realm, then the stored secret of
   the registrar in every region. Each step may be repeated and counts something already gone as done. A step that fails keeps the finalizer,
   so that the remains are visible. The finalizer on the object decides about the removal, never the switch
   `perOrgRealmEnabled`: a realm made while the switch was on holds people's accounts, and their right to erasure does not
   end when somebody turns the switch off. So the controller needs the client's secret with the switch off too.

**Why the controller and not the bridge:** the realm's life follows one Kubernetes object, the Organization. A finalizer, a
status and a requeue are what a controller has and a loop over a list has not.

**Why many small calls and not one import:** Keycloak leaves out its own default flows and client scopes when a creation
request names any. One import would also be a second code path beside the repair of a change.

**Why accounts from `spec.owners` and not at the first sign-in:** the `sovereign` realm holds the people of every
Organization. Being known there says who somebody is and not where that person belongs.

**Why the definition does not require an owner:** Organizations without one are valid today, and the Sovereign's own may be one.
A required field would refuse every later write to such an object, the removal of its finalizer included, on a cluster that
does not exempt unchanged fields. The condition of the controller is the guard: it removes nobody and says what is missing.

**Why a secret per realm for the bridge:** one shared secret would open every Organization's realm at once, and the client
`organization-realms` would let the bridge remove them.

**Patterns.** Bounded context: who belongs to an Organization is decided by the Organization object, Keycloak holds a
projection of it. Desired state with level-triggered reconciliation and read-back; synchronous calls from the controller to
Keycloak's administration interface behind one Go interface (dependency inversion, anti-corruption layer); asynchronous
coupling to the application-controller by a watch on the Organization's status and to the sso-bridge by the stored secret,
never by a call between them. Every write is idempotent, a failure is tried again after 30 seconds. Least privilege per
workload. Availability before consistency for applications that are delivered: while Keycloak cannot be read, a realm that was
Ready stays Ready with the error beside it, the condition `PerOrgRealmProvisioned` is False and the Organization is not Ready.
Consistency first for a new realm: it is Ready only after it was read back.

## Consequences

- An application of a customer's Organization gets its realm, its client and its secret without a hand, and opens for the
  people of that Organization only.
- The Organization page of `spec.owners` is the list of who may sign in. An invitation on the console's Team page writes the
  person, the role and the last day of the invitation into that list (`invitedUntil`). The sign-in to the Organization's
  console by that day takes the day away; only then does the person get the account. A removal there takes the entry out,
  and the account goes with it.
- A customer of an Organization's application who becomes an owner cannot sign in at first. The account made by the
  application is switched off until the Organization gives it another address and switches it on again, or removes it. An
  account that has the address as its user name too can only be removed, because a user name is not changed in this realm.
  The owner's account comes with the next pass.
- An account that was switched off this way stays off when the address leaves the list of owners, and nothing reports it:
  the controller does not record that it was the one. A person switches it on again (`docs/RUNBOOKS.md` 2.13).
- Until the first pass that sees both, an owner with a proven address who signs in lands in the customer's account that holds
  this address. What the owner sets there, a password for example, outlives the parting, so the Organization resets the
  account's credentials before it switches it on. The same is true while Keycloak refuses to switch the account off, because it breaks the realm's user
  profile; the condition says so.
- A changed e-mail address of an owner is changed in the `sovereign` realm and in `spec.owners` together, in this order: a
  listed address without an account gets one in the `sovereign` realm, and that realm holds one account per address. The
  pass that sees both makes a new account and removes the old one; if it is refused the new one and no other owner has an account, the old
  one stays with its link. While only the `sovereign` realm has the new address, the old account is parted from the person
  at the next pass, and the owner has no access until `spec.owners` follows.
- Without the lightweight token Keycloak would put the administration roles of every realm the client made into its token, about
  half a kilobyte per Organization. At 136 Organizations that token was 65,581 bytes and Keycloak refused every call of the
  controller with HTTP 431, for all Organizations at once. With it the token was 807 bytes with
  no realm made and 807 bytes at 300 realms.
- What stays the same with every Organization is the right that is given, `create-realm`, and the token. What Keycloak holds
  beside it grows: the client administers each realm it made until that realm is removed, so its secret still opens every
  Organization's realm. Keycloak adds that at every creation of a realm, and only an account that manages the users of the
  realm `master` could take it away again: such an account would hold more than this client does.
- Nobody changes the own e-mail address. A sovereign-admin changes it, and answers for the address belonging to that person.
- The first sign-in through a broker has no step in Keycloak that refuses an address that is not verified. What holds that way
  closed is that the address cannot be edited by its holder and that the controller checks it before it opens an Organization.
- A realm of an Organization's name that was made by hand or by the earlier path stays closed to the controller and shows as
  `RealmFailed`. The person who made it removes it, and the next pass creates it.
- An Organization that came through the signup funnel also runs a Keycloak of its own, for its mail server, its assistant and
  the sign-in of its console. This record does not remove it. Bought applications no longer sign in there: neither the API
  nor the application-controller names its address any more. A release that already stores that address keeps it, with the
  client and the secret of the same server.
- An Organization whose list of owners was emptied by mistake keeps its people, and people who should have left keep their
  access until an owner is named. Losing everybody by one wrong edit is the greater harm.
- The names `master` and `sovereign` can never be an Organization's realm.
- **Follow-up, not built: no static secret for the controller.** The client `organization-realms` proves itself with a secret.
  It could prove itself with the controller's own projected service-account token (a signed JWT whose issuer is the cluster).
  That takes four things: a Keycloak release in which the authentication of clients by Kubernetes service accounts is a
  supported feature, since in the 26.3 that is installed it is not there; an identity provider in the realm `master` that names
  the cluster's issuer, whose key set Keycloak must be able to read; a client whose authenticator is that signed token, bound to
  the subject of the controller's service account, instead of the secret; and in the controller a projected volume with
  Keycloak's address as the audience, read again at each token request. Then the secret, its two register entries and its
  copy to the peer regions go. In several regions each cluster is an issuer of its own and needs its own entry.
