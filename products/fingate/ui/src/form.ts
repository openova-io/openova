// The application form. A developer registers one application of a partner: the redirect
// addresses, the products asked for and a certificate request or a certificate. Sending it stores
// one request row for the bank to decide; nothing else is written.
//
// The client signs in with its certificate (mutual TLS, tls_client_auth) and nothing else: that is
// the only way the registrar registers a client, so the form offers no other. The form names no
// client id either: the registrar issues it at approval and the request's status shows it then.

import { h, type VNode } from "./dom.js";

// CLIENT_AUTH is the only client authentication the portal offers and accepts.
export const CLIENT_AUTH = "tls_client_auth";

export interface Draft {
  partnerId: string;
  legalName: string;
  contacts: string; // one e-mail address per line
  applicationId: string;
  redirectUris: string; // one address per line
  products: string[];
  webhook: string;
  pem: string;
}

export interface Submission {
  partnerId: string;
  legalName: string;
  contacts: string[];
  application: {
    id: string;
    clientAuth: typeof CLIENT_AUTH;
    redirectUris: string[];
    products: string[];
    webhook: string;
    certificateRequest?: string;
    certificate?: string;
  };
}

export function emptyDraft(): Draft {
  return {
    partnerId: "",
    legalName: "",
    contacts: "",
    applicationId: "",
    redirectUris: "",
    products: [],
    webhook: "",
    pem: "",
  };
}

const lines = (s: string): string[] =>
  s
    .split("\n")
    .map((l) => l.trim())
    .filter((l) => l !== "");

// submissionOf turns the draft into the body of POST /portal/v1/requests, or names what is missing
// before anything is sent. The portal checks the same rules again with the definitions' schema.
export function submissionOf(d: Draft): { submission: Submission } | { problems: string[] } {
  const problems: string[] = [];
  if (d.partnerId.trim() === "") problems.push("give the partner id");
  if (d.legalName.trim() === "") problems.push("give the partner's legal name");
  if (lines(d.contacts).length === 0) problems.push("give at least one contact e-mail address");
  if (d.applicationId.trim() === "") problems.push("give the application id");
  if (lines(d.redirectUris).length === 0) problems.push("give at least one redirect address");
  if (d.products.length === 0) problems.push("choose at least one product");
  const pem = d.pem.trim();
  let certificateRequest: string | undefined;
  let certificate: string | undefined;
  // A private key never leaves the developer's machine: the paste is refused before it is sent.
  if (pem.includes("PRIVATE KEY")) problems.push("remove the private key: paste only the certificate request or the certificate");
  else if (pem.includes("-----BEGIN CERTIFICATE REQUEST-----")) certificateRequest = `${pem}\n`;
  else if (pem.includes("-----BEGIN CERTIFICATE-----")) certificate = `${pem}\n`;
  else problems.push("paste a PEM certificate request or certificate");
  if (problems.length > 0) return { problems };
  return {
    submission: {
      partnerId: d.partnerId.trim(),
      legalName: d.legalName.trim(),
      contacts: lines(d.contacts),
      application: {
        id: d.applicationId.trim(),
        clientAuth: CLIENT_AUTH,
        redirectUris: lines(d.redirectUris),
        products: [...d.products].sort(),
        webhook: d.webhook.trim(),
        ...(certificateRequest !== undefined ? { certificateRequest } : { certificate }),
      },
    },
  };
}

export interface FormHandlers {
  edit: (field: keyof Draft, value: string) => void;
  toggle: (product: string) => void;
  send: () => void;
}

const valueOf = (e: Event): string => (e.target as HTMLInputElement).value;

function field(label: string, name: keyof Draft, value: string, edit: FormHandlers["edit"], hint?: string): VNode {
  return h(
    "label",
    null,
    label,
    h("input", { name, "data-test": `field-${name}`, value, oninput: (e: Event) => edit(name, valueOf(e)) }),
    hint ? h("span", { class: "hint" }, hint) : null,
  );
}

function area(label: string, name: keyof Draft, value: string, edit: FormHandlers["edit"], hint: string): VNode {
  return h(
    "label",
    null,
    label,
    h("textarea", { name, "data-test": `field-${name}`, rows: 4, value, oninput: (e: Event) => edit(name, valueOf(e)) }),
    h("span", { class: "hint" }, hint),
  );
}

export interface FormState {
  draft: Draft;
  products: string[]; // what the catalogue offers
  sending: boolean;
  problems: string[]; // the form's own checks or the portal's broken rules
  refusal: string; // the portal's sentence when it refused the request
  sent: string; // the id of the request just stored
}

export function formView(s: FormState, on: FormHandlers): VNode {
  const d = s.draft;
  return h(
    "section",
    { "data-test": "apply" },
    h("p", { class: "hint" }, "Register one application of a partner. The bank decides on the request; until then nothing is issued."),
    field("Partner id", "partnerId", d.partnerId, on.edit, "lower-case letters, digits and hyphens"),
    field("Legal name", "legalName", d.legalName, on.edit),
    area("Contact e-mail addresses", "contacts", d.contacts, on.edit, "one address per line"),
    field("Application id", "applicationId", d.applicationId, on.edit),
    h(
      "p",
      { class: "hint", "data-test": "client-id" },
      "The client id is issued by the bank's registrar when the bank approves the request; the request's status under My requests shows it then.",
    ),
    h("p", { class: "hint", "data-test": "client-auth" }, `The client signs in with its certificate: mutual TLS (${CLIENT_AUTH}), the only way the bank offers.`),
    area("Redirect addresses", "redirectUris", d.redirectUris, on.edit, "one https address per line"),
    field("Webhook address", "webhook", d.webhook, on.edit, "optional: where the bank posts events"),
    h(
      "fieldset",
      { "data-test": "products" },
      h("legend", null, "Products"),
      s.products.length === 0
        ? h("p", { class: "error" }, "This installation releases no product a partner may ask for.")
        : s.products.map((p) =>
            h(
              "label",
              { key: p },
              h("input", { type: "checkbox", name: `product-${p}`, "data-test": `product-${p}`, checked: d.products.includes(p), onchange: () => on.toggle(p) }),
              ` ${p}`,
            ),
          ),
    ),
    area("Certificate request or certificate", "pem", d.pem, on.edit, "paste the PEM text; the bank's registrar issues the certificate from a request"),
    s.problems.length > 0
      ? h("ul", { class: "error", "data-test": "problems" }, s.problems.map((p) => h("li", null, p)))
      : null,
    s.refusal !== "" ? h("p", { class: "error", "data-test": "refusal" }, s.refusal) : null,
    s.sent !== "" ? h("p", { class: "good", "data-test": "sent" }, `Request ${s.sent} is stored and waits for the bank's decision.`) : null,
    h("button", { class: "primary", "data-test": "send", disabled: s.sending, onclick: on.send }, s.sending ? "Sending the request" : "Send the request"),
  );
}
