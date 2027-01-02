# Sign-in contract, version 1

Status: version 1. Section 10 says which parts are served today. A part marked "not served yet" is fixed here so that both sides can build to it; an application must not rely on it before section 10 says "served today".
Owner: area SEC, secrets and trust. Only that area changes this file.

This file is the interface between an application and the sign-in service of the installation it runs on. It says what the application calls, what comes back, and what each side must check. Agenity, ioGrid and Ping are examples of such applications.

MUST is a duty that can be tested. MAY is allowed and never expected by the other side. Names in `code` are exact and case-sensitive. Times in tokens are seconds since 1970 in UTC; a check of a time allows 30 seconds for clocks that differ.

## 1. Scope and terms

| Term | Meaning |
|---|---|
| Installation | One deployed OpenOva, called a Sovereign elsewhere in these documents. |
| Sign-in service | The Keycloak of the installation. It speaks OpenID Connect. |
| Realm | One closed set of people and applications in the sign-in service. Its address is the **issuer**: `https://<sign-in host>/realms/<realm>`. |
| Application | A program a person signs in to. In the realm it is a **client** with a `client_id`. |
| Way in | How a person proves who they are first: Apple, Google, an e-mail link, OpenOva, or another company's sign-in service. |
| OpenOva (as a way in) | The person signs in with their account in the installation's own realm, `sovereign`, and that realm hands them on. |
| Second step | A further proof after the way in: an authenticator app or a passkey. |
| Administrator | A person who may change the application's sign-in settings. |

Each application keeps its own people and roles. The sign-in service says who somebody is. It never decides what they may do in an application: an application MAY read the claim `groups` of an Organization's realm, and what a group may do is the application's own rule. There is no central account above the realms.

An application that runs without the platform (Agenity on a PC) has no installation. It MUST follow sections 3, 5 and 6 with code of its own. Sections 2, 4, 7 and 8 name the lines that hold for it.

## 2. What an application calls and what comes back

### 2.1 Becoming a client

On the platform an application registers by a ConfigMap with the label `sso.openova.io/app-registration`. Its fields and limits are in `platform/sso-bridge/README.md`. The chart receives its realm and issuer as `openova.identity.realm` and `openova.identity.issuerURL`. An application MUST take the issuer from there and MUST NOT build it from a host name.

Redirect addresses are exact `https` addresses, without a wildcard. A phone app uses an `https` link that its system has tied to the app, not a scheme of its own.

### 2.2 The calls

1. **Discovery.** `GET <issuer>/.well-known/openid-configuration`. The application takes every other address from this answer. Its `issuer` MUST equal the issuer the application was given; otherwise the application stops. A program inside the cluster MAY call the token, key and user-info addresses at the service's inside address; the issuer it compares stays the public one.
2. **Authorization request.** The browser goes to `authorization_endpoint` with `response_type=code`, `client_id`, `redirect_uri`, `scope=openid email profile`, and a fresh random `state`, `nonce` and PKCE challenge (`code_challenge_method=S256`). Every client MUST use PKCE, also one with a secret. This is the only flow for a person: no password is sent by an application, and no token comes back in an address.
3. **Answer.** The application checks `state`, and checks that `iss` in the address, when present, equals the issuer. It then sends the code with the PKCE verifier to `token_endpoint`. A client with a secret proves itself by `client_secret_basic`.
4. **Token answer.** It holds `id_token`, `access_token`, `refresh_token`, `expires_in`. The application reads the person from the `id_token` only. It treats the access and refresh tokens as opaque text.
5. **User info.** `GET userinfo_endpoint` with the access token gives `sub`, `email`, `email_verified` and the profile. It is never proof of a way in or a second step. Its `sub` MUST equal the one of the `id_token`.

### 2.3 The claims of the `id_token`

The application MUST check the signature against the keys at `jwks_uri` (it reads them again when it meets an unknown `kid`), and refuse `alg` `none` and every symmetric algorithm.

| Claim | Type | Meaning, and what the application does |
|---|---|---|
| `iss` | text | The realm. MUST equal the issuer, character by character. |
| `sub` | text | The person in this realm. It never changes. The realm MUST NOT give it to anybody again, also not after the account was deleted, and not to the same person who comes back. `iss` and `sub` together are the key of a person. |
| `aud` | text or list | MUST contain the own `client_id`. If it holds others as well, `azp` MUST be the own `client_id`. |
| `exp` | number | End of the token. Later than that it is refused. |
| `nonce` | text | MUST equal the one of the request. |
| `auth_time` | number | When the person last completed a step at the sign-in service. The realm MUST write it into every `id_token`; a renewal does not move it. Missing: the time is not known, and the token is no fresh proof. |
| `email` | text | The address. It can change. Never the key of a person. |
| `email_verified` | true or false | Only the value `true` makes the address usable. Missing or `false`: the application acts as if there were no address. |
| `amr` | list of text | Which way in and which second step (2.4). |
| `acr` | text | How strong the sign-in was (2.4). |
| `way_iss` | text | The outside signer of the way in: for `apple` `https://appleid.apple.com`, for `google` `https://accounts.google.com`, for `sso` the issuer of the company's service. Present only for these three. |
| `way_sub` | text | The person's subject at that signer. Present exactly when `way_iss` is. Both are for recording, and for a join in one sitting (section 5). They are never the key of a person by themselves. |

### 2.4 `amr` and `acr`: closed lists for version 1

| `amr` value | Kind | Meaning |
|---|---|---|
| `apple` | way in | Sign in with Apple |
| `google` | way in | Sign in with Google |
| `email_link` | way in | A link or a one-time code sent to the person's address |
| `openova` | way in | The person's account in the installation's own realm |
| `sso` | way in | Another company's sign-in service |
| `otp` | second step | A code of an authenticator app (TOTP) |
| `passkey` | second step, and both steps when it stands alone | A passkey or security key, with the device's own check of the person |
| `recovery_code` | second step | One of the person's recovery codes |

- The realm writes the way into the realm that signed the token. Somebody who used Google at the realm `sovereign` and was handed on from there has `openova`, not `google`.
- `amr` holds at most one way in and at most one second step, in any order. It holds no way in only when the person signed in with a passkey alone: then it is `["passkey"]`.
- The second step of somebody who came by `openova` is the one of their account in the realm `sovereign`. It is set up and asked there and handed on: `["openova","otp"]`. Everybody else has the second step in the realm that signs the token.

| `acr` value | Meaning |
|---|---|
| `one_step` | The way in alone |
| `two_steps` | The way in and a second step, or a passkey, or a company's sign-in service that answers for its own second step (section 6, rule 5) |

- To decide "was there a second step", an application MUST read `acr` and accept only the exact value `two_steps`. Any other value, and a missing `acr`, is one step. The numbers Keycloak writes today (`0`, `1`) are therefore one step.
- An `amr` value that is not in the list MUST be ignored. It is no way in and no second step. A missing `amr`, or one without a known value, means "way in not known": the sign-in is valid, and it is one step.
- `amr` is for showing and recording. It never replaces the check of `acr`.

### 2.5 The application's own session

- The application MUST renew with the refresh token at least every 15 minutes while a person is active, and before the first action after a longer pause. If the realm refuses with `invalid_grant`, it MUST end its session. If the realm does not answer, the session MAY go on for at most 15 more minutes.
- Signing out ends the application's session and sends the browser to `end_session_endpoint` with `id_token_hint`.

## 3. The switches

1. Each way in has one switch **per application**. The Application's Blueprint says whether it is for a company's installation or a public product. The start values: in a company's installation `openova` is on and the others are off; in a public product `apple`, `google` and `email_link` are on and the others are off. `sso` has one switch for each company's service.
2. The switches are data of the realm, kept with the client. They are not settings of the application's chart and need no new delivery.
3. The application reads them with one call, without a credential: `GET <sign-in options address>?client_id=<client_id>`. The address reaches the chart as `openova.identity.signInOptionsURL`, beside the issuer; an application MUST take it from there and MUST NOT build it from the issuer or a host name. The platform serves it; which of its parts answers is not part of this contract. An unknown `client_id` gets 404.

```json
{
  "version": 1,
  "client_id": "example",
  "ways": [
    {"id": "apple", "name": "Apple", "state": "on", "hint": "apple"},
    {"id": "google", "name": "Google", "state": "not_set_up", "hint": "google"},
    {"id": "email_link", "name": "E-mail link", "state": "on", "hint": "email_link"},
    {"id": "openova", "name": "OpenOva", "state": "off", "hint": "openova"},
    {"id": "sso", "name": "Example Ltd", "state": "on", "hint": "sso-example"}
  ],
  "joining": "automatic",
  "second_step": {"kinds": ["otp", "passkey"], "required_for": "administrators"},
  "set_up_url": "https://<sign-in host>/...",
  "manage_url": "https://<host>/..."
}
```

4. `state` is `on`, `off` or `not_set_up` (no registration, section 4). The order is the order of the lines on the page: Apple, Google, e-mail link, OpenOva, then the companies by name. An application MUST show a button only for `on`. It MAY keep the answer for 60 seconds. Without an answer it shows one button "Sign in" that starts the ordinary request; the realm's own page then offers the ways.
5. A button sends the ordinary request of 2.2 with `kc_idp_hint=<hint>`. The hint only chooses the page. It opens nothing that is off.
6. **The switch counts at the realm.** The realm MUST refuse a way that is off for this client (rule 10 is the only exception): for a new sign-in, for a link or code sent before it went off, for a request of an older app, for a renewal (2.5), and for a person whose session in the realm came by that way from another application. That last person is shown the ways that are on.
7. Switches are changed on the page at `manage_url`, which the platform serves. The application's administration has an entry "Sign-in" that opens it. The page admits whoever may change this Application in its Organization. An application without the platform has the page itself, with the same lines in the same order.
8. Before a way goes off the page says how many people of this application have used only that way.
9. The last way with the state `on` cannot be switched off: the realm refuses the change, not only the page. A passkey is not counted as a way here, because not everybody has one.
10. **Emergency way.** In the realm of an Organization, an owner of that Organization can always sign in with `openova`, also while its switch is off, by a request with `kc_idp_hint=openova`. A product's realm (section 8) has no emergency way: its staff sign in at the Organization's realm. An application without the platform gives its first person an emergency way of its own that no switch closes.
11. **Who may come in** is a setting of the application, beside the switches: `everybody`, or `added` (only people an administrator added). The application enforces it after the sign-in, because it keeps its own people. With `added` it lets in a person whose `iss` and `sub` it knows, or whose verified address stands on an open invitation; the invitation is then used up and bound to `iss` and `sub`. Everybody else is refused and no record of a person is made; in a company's installation they get the page of section 9 rule 5, not an error. The start value is `added` in a company's installation and `everybody` in a public product.

## 4. One registration for each installation

1. Apple and Google are registered once for each installation, at the sign-in service. The realms hand the two ways on. Turning on a switch therefore needs no key and nothing to type.
2. An application on the platform MUST NOT hold a registration at Apple or Google, with one exception: it must show its own name on Google's page. Its registration is then entered at its realm, never in the application. Until this section is served, an application keeps the registration it has.
3. An application without the platform has one field for each of the two ways that takes its own registration. While the field is empty the way is `not_set_up`.
4. **Phone app.** The app opens the authorization request in the system's sign-in sheet (on iPhone the web authentication session, on Android a browser tab), never in a web view of its own. It is a client without a secret, with PKCE. All switches apply and nothing more is registered. Build this first.
5. **Native buttons** of Apple or Google inside an app give a token made for the app's own identifier. The realm accepts such a token only if that identifier is in the installation's list of accepted app identifiers; an installation has one Apple team and one Google project for them. The realm checks it and answers with tokens of its own (2.3); an application's server MUST NOT accept the token of Apple or Google in place of them. The call that hands the token to the realm is not fixed in version 1 yet, so nobody can build on it.

## 5. One person, several ways

All of this happens inside one realm. Between two realms nobody is joined by this contract.

1. **Joining is a setting of the realm**, `joining` in the answer of section 3. `automatic` is the start value, and the value of every Organization's realm. `one_sitting` is what a product's realm MAY ask for. With `automatic`, `apple`, `google`, `email_link` and `openova` with the same verified address are the same person: the same `sub`. Addresses are compared whole, without regard to upper and lower case. An address the way does not mark as verified joins nothing.
   With `one_sitting` the same address joins nothing: each way starts a person of its own, and two people of the realm may have the same `email`. Ways are joined only as rule 3 says. The value MUST NOT change from `one_sitting` to `automatic` once the realm holds a person. An application that needs `one_sitting` reads `joining` at its start and with every later answer. If it reads anything else, or the field is missing, it MUST NOT sign anybody in and says why.
2. A company's sign-in service speaks only for addresses of its own company. Its entry names the domains, and each domain is proved by a DNS record before it counts. The realm refuses a person whose address lies outside them. Inside them rule 1 holds, with the realm's own value of `joining`. A subdomain is a domain of its own.
3. Apple can give a hidden address. It is a verified address that matches no other, so the person starts as a new one. They join it themselves: signed in, they open `set_up_url` and sign in with the other way once. Both logins are thereby proved in one sitting. If the other way already belongs to another person of the realm, the join is refused and says so; version 1 does not merge two people.
4. An application MUST use `iss` and `sub` as the key of a person. It MUST NOT merge two of its people because their addresses are equal. It MAY join two of them after both signed in to it in one sitting. It MAY be stricter than rule 1 in what it lets a person do, as Ping is with its levels.

## 6. The second step

1. Two kinds, one switch each: `otp` and `passkey`. Whoever sets up the first one receives recovery codes at once; each works one time.
2. A code by SMS is never a second step in this contract, and neither is a mail to somebody who came by `email_link`. The one exception is Ping: its proved phone number is a level of Ping's own, asked by Ping. It never appears in `amr` or `acr`, and it is never the only step above Ping's level 1.
3. **Who must** is `second_step.required_for`: `nobody`, `administrators` or `everybody`. The start value is `administrators` in a company's installation and `nobody` in a public product. With `nobody` everybody still may.
4. The application enforces it, because only it knows its administrators. If the person is among those who must and `acr` is not `two_steps`, the application sends a new request with `acr_values=two_steps` before it shows anything else. The realm then asks for the second step alone, not for the way in again.
5. A company's sign-in service does its own second step. The realm writes `two_steps` with `amr` `["sso"]` and does not ask again, unless the administrator switched on "ask here too" for that service; then the realm writes `one_step` until its own second step is done.
6. A passkey counts as both steps.
7. If a request asks for `two_steps` and the person has set up none, the realm answers `one_step`. If the person has one, the realm MUST NOT answer `one_step` to such a request: it answers `two_steps` or an error. So `one_step` in the answer means "none set up". The application then sends the person to `set_up_url`. The realm asks for the way in again before it lets anybody set up a first second step or change an existing one; for a change it asks for the existing second step too.
8. **Lost phone:** a recovery code. Otherwise it is reset: in the realm `sovereign` by a `sovereign-admin`, in an Organization's realm by an owner of the Organization, in a product's realm by whoever may change the Application. A reset only removes the second step. It gives whoever does it no code, link or password, and the person still comes in by their own way. It is logged and mailed to the person.

### 6.1 Asked again before a risky act

These acts always need a fresh proof, whatever rule 3 says: **a payout, deleting an account, changing the sign-in page, giving somebody administrator rights.** An application MAY add acts of its own.

1. The server keeps the act (what, for whom, how much) under the `state` of a new authorization request with `acr_values=two_steps` and `max_age=0`.
2. The realm asks the person again, although they have a session. For `sso` it asks the company's service for a fresh sign-in; if that service's answer does not prove one by `auth_time`, the realm asks for a second step of its own.
3. The application accepts the answer only if all of these hold: every check of 2.3; `iss` and `sub` are those of the running session; `auth_time` is not earlier than the moment of the request; `acr` is `two_steps`. It MUST check this in the answer. Having asked is no proof.
4. One answer is good for the one act under its `state`, once, within 5 minutes.
5. If the answer is `one_step`, the act is refused and the person is led to `set_up_url`. Two exceptions:
   - A person who deletes their own account and has no second step is accepted with `one_step` and a fresh `auth_time`, so that nobody must set something up in order to leave. Apple and Google may answer such a repeated sign-in without asking the person; this proof is weaker, and no other act accepts it.
   - Ping, for a payout of a person at its level 1 or below: there the fresh `auth_time` together with Ping's own step (its proved number, section 6 rule 2) is the proof, as Ping's own levels say. Above level 1 this rule holds for Ping as for everybody.

An access token, a renewed token or an exchanged token (section 7) is never a proof for a risky act.

## 7. A proof for another application

Two cases. In both the realm signs, and the application's own word counts for nothing.

**A. The person is at the screen: nothing is handed over.** The receiving application is a client of the realm the person is signed in to. The first application opens the receiver's page and MAY add `iss=<issuer>` as a hint. It MUST NOT add a token, an address or a name. The receiver looks the hint up in its own list of issuers, refuses an unknown one, and runs its own sign-in (2.2) there. The person has a session in that realm, so no second login is shown. The receiver gets a token made for itself.

**B. No person is at the screen: token exchange (RFC 8693).** The first application's server calls the realm's `token_endpoint` with its own client secret and:

| Field | Value |
|---|---|
| `grant_type` | `urn:ietf:params:oauth:grant-type:token-exchange` |
| `subject_token` | the person's access token, issued to this application |
| `subject_token_type` and `requested_token_type` | `urn:ietf:params:oauth:token-type:access_token` |
| `audience` | the `client_id` of the receiver |

- The realm allows it for each pair of clients, in one direction. The receiver's registration names the applications it accepts. Every other pair is refused. A client without a secret can never exchange.
- The new token has the receiver as its only `aud`, the first application as `azp`, the same `sub`, `email` and `email_verified`, and ends after at most 15 minutes. There is no refresh token and no `id_token` with it.
- **The mark.** The realm MUST write the claim `act` (RFC 8693) into every exchanged token: `{"sub": "<client_id of the first application>"}`, the same value as `azp`. A token of a person's own sign-in never has `act`.
- An exchanged token is never accepted where a sign-in is asked: a receiver MUST NOT open a session from it. It refuses for a sign-in every token that has `act`, whose `azp` is not its own `client_id`, or that it did not fetch itself with its own code and `nonce` (2.2).

**What the receiver checks in case B**, each of them, before it acts:

1. The signature, against the keys published by the issuer.
2. `iss` is in the list of issuers the receiver was given for this installation. The caller alone can never name an issuer; an unknown one is refused, and its address is not called.
3. `aud` is its own `client_id`, `azp` is an application it accepts, and `act.sub` equals `azp`.
4. `exp` is not past, and the claim `typ` is `Bearer` (so an `id_token` is refused).
5. `email_verified` is `true` before it uses `email`. Otherwise it uses `iss` and `sub` alone.

**How far a proof counts.** A proof counts only as far as whoever signed it may speak. A realm speaks for the people of that realm and for nobody else: the same address in a token of another realm is not the same person. An application without the platform is an issuer only for the people it vouches for; a receiver accepts it only after its own administrator entered that issuer, and its `email` is treated as not verified.

## 8. Which realm holds whom

| People | Realm | Who makes it |
|---|---|---|
| The administrators of the installation, and the members of its own Organizations | `sovereign` | the installation |
| The members of an Organization | the realm of that Organization, as today (`docs/adr/0069-every-organization-has-a-realm-of-its-own-kept-by-the-organization-controller.md`) | the organization-controller |
| The public customers of a product | a realm of that product, one for each installed Application | the product's Blueprint asks for it, and the organization-controller makes it; no chart writes to Keycloak |

- A product's realm receives the installation's Apple and Google registration (section 4). There a first sign-in by `apple`, `google` or `email_link` makes a person. In an Organization's realm a first sign-in never makes one: the person must have been added.
- Customers are never put into the realm of an Organization's members. A customer is thereby never mistaken for a member.
- **A product's realm holds customers only, and nobody can act as one of them there.** It has no account of an administrator. No person and no client, the platform's own service clients included, may hold the right to impersonate, get a token for the `sub` of somebody who did not sign in (section 7 B starts from a token the person's sign-in gave), or set a customer's password, address, ways in or second step; the reset of section 6 rule 8 only removes. The realm MUST refuse it.
- This rule binds the accounts of the realm and the platform's programs. Whoever runs the sign-in service itself and holds its signing key or database can always sign a token. An application that must hold also against them needs a proof of its own.
- The staff of a product sign in at the Organization's realm. The product is then a client of two realms and keeps two issuers apart.
- **The list of issuers** (section 7) therefore has, for a product with a realm of its own: that realm, and each Organization's realm whose applications it serves. The platform gives the list to the product as settings, and the product is registered as a client in each realm on it. A product MUST NOT add an issuer because a token or a caller names it.
- Somebody who comes from an Organization's realm is a second person to such a product, with another `iss` and `sub`. The product joins them to an existing customer only after that customer has signed in by both in one sitting.
- The product's realm ends only when the Application is deleted together with its data.

## 9. Organizations

1. **Members.** A member of an Organization is somebody its owners or administrators added. In the Organization's realm every member stands in one of three groups: `org-admins` (owner, admin), `org-ops` (developer; the Team page calls it Member) or `org-viewers` (viewer). An account of that realm in none of the three is not a member.
2. An installation's own Organizations share the realm `sovereign`. There a member stands in the group named like the Organization's short name (its slug), and that realm also holds people who are no members.
3. **`groups` is the only claim about membership**: a list of plain group names. An application asks for it with the scope `groups`. What a group may do is the application's own rule. A missing claim or an unknown group gives no right.
4. **A first sign-in never makes a member.** No code reaches an application of the Organization for somebody who was not added. An application for members MUST still refuse a token without a group it knows; in the realm `sovereign` such a token can reach it.
5. **Somebody who was not added gets a page, never an error.** The realm shows it; the application does nothing and learns nothing. The page names the installation or Organization and has one button, "Ask to be let in". The request goes to the owners and administrators, who say yes with a role, or no. It gives no right and shows nothing else about the Organization. One person has at most one open request for an Organization. After a yes the person signs in again. An application without the platform has such a page itself.
6. **Inviting to an address.** A mail goes out at once. The invitation counts only for that address, verified, and once. Somebody who comes with another address is not the invited person: that address is invited too, or the person signs in with the invited one and joins the other login to it (section 5, rule 3).
7. **Inviting by a link** that the inviter hands over personally. The platform makes it for an owner or administrator, for one Organization and one role. It works once, for 24 hours, for whatever login the person uses, a hidden address included. Opening it uses nothing up; the first person who completes a sign-in with it does, and it is then bound to their `iss` and `sub`. It can be withdrawn until then. The role is developer or viewer: a link for owner or admin MUST be refused. By link or address, nobody gives a role above their own.
8. **Two Organizations.** With a realm each, one person in two Organizations is two sign-ins at two issuers, with two values of `sub`. To an application they are two people unless it joins them after both sign-ins in one sitting. In the realm `sovereign` it is one `sub` with two groups. An application that serves several Organizations (section 8, list of issuers) MUST show a switch at the top when this browser's person has signed in to it at more than one issuer, or has more than one group it serves. Choosing another issuer runs the sign-in of 2.2 there; whoever has a session there sees no second login.
9. **Leaving and a changed role.** An application MUST read `groups` again at every renewal (2.5) and apply it at once. When somebody leaves, the realm refuses the renewal (`invalid_grant`), or, in the realm `sovereign`, the group is missing. Both end the session, at the latest 15 minutes after the realm was changed. It MAY keep the person's data. It MUST NOT let somebody in because it knew them as a member before.
10. **The event** makes rule 9 faster and never replaces it. Subject `catalyst.member.changed.v1` in `docs/contracts/C3-event-subjects.yaml`, a CloudEvent delivered at least once, sent after the realm was changed. Its data: `organization` (slug), `iss`, `sub`, `roleBefore`, `roleAfter` (`owner`, `admin`, `developer`, `viewer` or `none`), `changedAt` (RFC 3339). No address and no name. An application gets only the events of its own Organization. It drops a repeated event by the CloudEvent's `id` and one with an older `changedAt`, then renews that person's sessions at once and goes by the answer. An event never lets anybody in.
11. **The list** is one read route, so that an application can offer people who have not signed in to it yet. `GET <members address>`; the address reaches the chart as `openova.identity.membersURL`. The caller is the Application's own service account, by its projected token. The answer is `{"version": 1, "organization": ..., "iss": ..., "members": [{"sub", "name", "email", "role"}]}`, for the Application's own Organization only. Being on the list is no sign-in.
12. **Never without an owner.** An Organization can have several owners, and an owner can make another member an owner and step back. The last owner cannot leave, be removed or get a lesser role: the platform refuses it.

## 10. What is served today

READ from the files on `main`, 2 January 2027. Nothing in this table was tried on a running installation.

| Section | State | What was read |
|---|---|---|
| 2.1, 2.2 Registration, code flow | Served today. PKCE is enforced for clients without a secret only | `platform/sso-bridge/README.md`, `platform/sso-bridge/chart/templates/configmap-reconciler.yaml`; the issuer reaches a chart through `core/controllers/application/internal/controller/application_controller.go` |
| 2.3 Claims but `amr`, `acr`, `way_iss`, `way_sub` | Served today. `sub` is a random value Keycloak makes for each account, and `auth_time` comes with the scope `basic`; both are Keycloak's own behaviour, not measured here | the scopes `basic`, `email`, `profile` of a registration, same files |
| 2.3 `way_iss`, `way_sub` | Not served yet | no mapper writes them |
| 2.4 `amr`, `acr` with these values | Not served yet | no realm definition writes `amr`; `acr` is Keycloak's own number |
| 2.5 Renewal | Partly: tokens last at most 15 minutes; a renewal does not look at a switch | `core/controllers/organization/internal/controller/organization_realm.go` |
| 3 Switches, `sign-in-options`, page | Not served yet | no such setting or route found. Rule 11 is the application's own and needs nothing from the platform |
| 4 Apple, Google | Not served yet. The storefront has Google code of its own, outside the realms | `core/services/auth/handlers/routes.go`; no Apple or Google in `platform/keycloak/chart/templates/configmap-sovereign-realm.yaml` |
| 4 Phone app, system sheet | Partly: a client without a secret and exact `https` redirects are accepted; no phone app on it was read | `platform/sso-bridge/README.md` |
| 4 Native buttons, accepted identifiers | Not served yet | no such list found |
| 5 `joining` | Not served yet: no realm has the setting, and an Organization's realm allows an address once only | `organization_realm.go` (`duplicateEmailsAllowed`) |
| 5 One person | Partly: an Organization's realm links `openova` by verified address to a person who was added. A company's service makes no person in the realm `sovereign` and links a known one after a proof; it has no list of domains. Joining a hidden address: not served yet | `organization_realm.go` and `organization_controller.go` in `core/controllers/organization/internal/controller/` |
| 6 Second step, 6.1 risky act | Not served yet. Passkey registration exists in the realm `sovereign`, and nobody is led to it | `configmap-sovereign-realm.yaml`, `docs/adr/0044-notification-service-of-a-parent-sovereign.md` |
| 7 A, same realm | Served today where both applications are clients of one realm. A list of several issuers, and a client in the realm of another Organization: not served yet | `platform/sso-bridge/README.md` |
| 7 B, token exchange and its mark | Not served yet: the registration switches it off for every client in an Organization's realm | `configmap-reconciler.yaml`, attribute `standard.token.exchange.enabled` |
| 8 Organization's realm | Served today | `organization_realm.go` |
| 8 Nobody acts as another person | Not served yet as a rule. In the realm `sovereign` the platform's engine holds the role `impersonation` and `manage-users`, and the group of the sovereign-admins has every right. In an Organization's realm no client is given that role: the one client for registrations has four rights on clients and the realm, none on people. The organization-controller's own account makes the realm and its people, and so has every right over it | `configmap-sovereign-realm.yaml` (`clientScopeMappings`, service account), `organization_realm.go` (`registrarRoles`) |
| 8 A product's realm | Not served yet. It needs a decision record first, because decision record 0034 refused a second realm asked for by a Blueprint, for open banking. Until then a product with public customers is installed in an Organization of its own, as that record does | `docs/adr/0034-later-products-ai-hub-and-open-banking.md` (P14) |
| 9 Rules 1 to 4, 9, and 8 without the switch | Served today | `organization_realm.go`, `group_members.go` and `organization_controller.go` in `core/controllers/organization/internal/controller/`; decision record 0069 |
| 9 Rule 5, page to ask | Not served yet: the person gets an error page of the realm | decision record 0069, decision 4 |
| 9 Rule 6, to an address | Partly: the invitation for the verified address was merged on 2 January 2027. **No mail goes out yet; it is the first part to be built.** Joining another login: not served yet | `core/services/shared/orgmembers/orgmembers.go`; `catalyst.member.invited` in `docs/contracts/C3-event-subjects.yaml` has no producer |
| 9 Rule 7, link; rules 10 and 11, event and list | Not served yet. How an application is given access to its events is not fixed yet | no such link, subject or route found |
| 9 Rule 8, switch | The Organization console has one. In an application it is the application's own | `core/console/src/components/Sidebar.svelte` |
| 9 Rule 12, owners | Partly: the Team page can neither remove or change the owner nor add a second one. Handing over: not served yet | the Team page's service under `core/services/`; `products/catalyst/chart/crds/organization.yaml` (`owners`, at least one person) |

Today an Organization's realm offers one way in: `openova`, which is a six-digit code by e-mail at the realm `sovereign`.

An application can build now, without waiting: 2.1, 2.2, 2.3, the reading rules of 2.4 (a missing or unknown value is one step), 2.5, rule 11 of section 3, rule 4 of section 5, case A of section 7 in one realm, and rules 1 to 4, 8 and 9 of section 9. Where a risky act needs `two_steps` and the realm cannot give it yet, the application keeps the check it has today and MUST NOT record it as a second step of this contract.

## 11. Versions

- Within version 1 changes only add: a new field in an answer, a new `amr` value, a new risky act offered but not demanded, a part that becomes served. An application MUST ignore fields it does not know, and treats unknown values as 2.4 says.
- `version` in the answer of `sign-in-options` stays `1` for as long as this file holds.
- A version 2, in a file of its own, is needed to: change the meaning of a value or claim, remove one, add a third `acr` value, change what `sub` stands for, demand a further risky act, or change which realm holds whom.
- Version 1 is then served beside version 2 until every application of the catalog has moved.
