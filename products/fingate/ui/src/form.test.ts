import { expect, test } from "vitest";
import { byTest, findAll, textOf } from "./dom.js";
import { emptyDraft, formView, submissionOf, type Draft, type FormState } from "./form.js";

const CSR = "-----BEGIN CERTIFICATE REQUEST-----\nMIIB\n-----END CERTIFICATE REQUEST-----";
const CERT = "-----BEGIN CERTIFICATE-----\nMIIC\n-----END CERTIFICATE-----";

function filled(): Draft {
  return {
    partnerId: " acme-pay ",
    legalName: "Acme Payments LLC",
    contacts: "dev@acme.example\n\n  ops@acme.example  \n",
    applicationId: "wallet",
    redirectUris: "https://acme.example/cb\n",
    products: ["payments", "accounts"],
    webhook: "",
    pem: `\n${CSR}\n\n`,
  };
}

test("an empty form names every missing part and sends nothing", () => {
  expect(submissionOf(emptyDraft())).toEqual({
    problems: [
      "give the partner id",
      "give the partner's legal name",
      "give at least one contact e-mail address",
      "give the application id",
      "give at least one redirect address",
      "choose at least one product",
      "paste a PEM certificate request or certificate",
    ],
  });
  expect(submissionOf({ ...filled(), pem: "MIIB" })).toEqual({ problems: ["paste a PEM certificate request or certificate"] });
  const key = "-----BEGIN PRIVATE KEY-----\nMIGH\n-----END PRIVATE KEY-----";
  for (const pem of [`${CSR}\n${key}`, `${CERT}\n${key}`, key.replace(/PRIVATE KEY/g, "EC PRIVATE KEY")]) {
    expect(submissionOf({ ...filled(), pem })).toEqual({ problems: ["remove the private key: paste only the certificate request or the certificate"] });
  }
});

test("a filled form becomes the body the portal takes, a request and a certificate in their own fields", () => {
  expect(submissionOf(filled())).toEqual({
    submission: {
      partnerId: "acme-pay",
      legalName: "Acme Payments LLC",
      contacts: ["dev@acme.example", "ops@acme.example"],
      application: {
        id: "wallet",
        clientAuth: "tls_client_auth",
        redirectUris: ["https://acme.example/cb"],
        products: ["accounts", "payments"],
        webhook: "",
        certificateRequest: `${CSR}\n`,
      },
    },
  });
  const withCert = submissionOf({ ...filled(), pem: CERT });
  if (!("submission" in withCert)) throw new Error(withCert.problems.join("; "));
  expect(withCert.submission.application.certificate).toBe(`${CERT}\n`);
  expect("certificateRequest" in withCert.submission.application).toBe(false);
});

test("the form names no client id before approval and offers only mutual TLS", () => {
  const on = { edit: () => undefined, toggle: () => undefined, send: () => undefined };
  const s = state();
  const text = textOf(formView(s, on));
  // The registrar issues the client id at approval; the form cannot know it and shows none,
  // not even one joined from what the partner typed.
  for (const id of ["acme-pay.wallet", `${s.draft.partnerId}.${s.draft.applicationId}`]) {
    expect(text).not.toContain(id);
  }
  expect(text).not.toContain("<partner>");
  expect(textOf(byTest(formView(s, on), "client-id"))).toBe(
    "The client id is issued by the bank's registrar when the bank approves the request; the request's status under My requests shows it then.",
  );
  // Mutual TLS is the only client authentication offered: no choice, no key-set address.
  expect(text).toContain("mutual TLS (tls_client_auth)");
  expect(text).not.toContain("private_key_jwt");
  expect(text).not.toContain("Key-set address");
  expect(findAll(formView(state(), on), (n) => n.tag === "select")).toHaveLength(0);
});

function state(over: Partial<FormState> = {}): FormState {
  return { draft: filled(), products: ["accounts", "payments"], sending: false, problems: [], refusal: "", sent: "", ...over };
}

test("the form shows the offered products, the problems, the refusal and the stored request", () => {
  const calls: string[] = [];
  const on = {
    edit: (f: keyof Draft, v: string) => calls.push(`edit ${f}=${v}`),
    toggle: (p: string) => calls.push(`toggle ${p}`),
    send: () => calls.push("send"),
  };
  const view = formView(state(), on);
  const boxes = findAll(byTest(view, "products"), (n) => n.props.type === "checkbox");
  expect(boxes.map((b) => [b.props["data-test"], b.props.checked])).toEqual([
    ["product-accounts", true],
    ["product-payments", true],
  ]);
  (byTest(view, "product-accounts").props.onchange as () => void)();
  (byTest(view, "field-legalName").props.oninput as (e: unknown) => void)({ target: { value: "Acme" } });
  (byTest(view, "send").props.onclick as () => void)();
  expect(calls).toEqual(["toggle accounts", "edit legalName=Acme", "send"]);
  expect(findAll(view, (n) => n.props["data-test"] === "problems")).toHaveLength(0);
  expect(textOf(byTest(view, "send"))).toBe("Send the request");

  const refused = formView(state({ problems: ["choose at least one product"], refusal: "Refused: the request breaks 1 rule(s)" }), on);
  expect(textOf(byTest(refused, "problems"))).toBe("choose at least one product");
  expect(textOf(byTest(refused, "refusal"))).toBe("Refused: the request breaks 1 rule(s)");

  const busy = formView(state({ sending: true }), on);
  expect(byTest(busy, "send").props.disabled).toBe(true);
  expect(textOf(byTest(busy, "send"))).toBe("Sending the request");

  const sent = formView(state({ sent: "42", draft: emptyDraft() }), on);
  expect(textOf(byTest(sent, "sent"))).toBe("Request 42 is stored and waits for the bank's decision.");
  expect(byTest(sent, "product-accounts").props.checked).toBe(false);

  const none = formView(state({ products: [] }), on);
  expect(textOf(byTest(none, "products"))).toBe("ProductsThis installation releases no product a partner may ask for.");
});
