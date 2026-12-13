import { expect, test } from "vitest";
import { catalogueView, parseCatalogue, productsOf } from "./catalogue.js";
import { byTest, findAll, textOf } from "./dom.js";
import { catalogue } from "./fakes.js";

test("the catalogue answer is read as served and a field of the wrong kind is named", () => {
  expect(parseCatalogue(JSON.parse(JSON.stringify(catalogue())))).toEqual(catalogue());
  expect(() => parseCatalogue({ apis: [] })).toThrow("the catalogue names no profile");
  expect(() => parseCatalogue({ profile: "uae-v4" })).toThrow("the catalogue lists no interfaces");
  const c = catalogue() as unknown as { apis: Record<string, unknown>[] };
  delete c.apis[0].server;
  expect(() => parseCatalogue(c)).toThrow("the catalogue: an interface has no server");
  const d = catalogue() as unknown as { apis: Record<string, unknown>[] };
  d.apis[1].released = "yes";
  expect(() => parseCatalogue(d)).toThrow("the catalogue: interface payment-initiation is not readable");
  const e = catalogue();
  (e.apis[0].operations[0] as unknown as Record<string, unknown>).offered = undefined;
  expect(() => parseCatalogue(e)).toThrow("the catalogue: an operation of account-information is not readable");
});

test("a developer may ask only for the released families a partner calls", () => {
  expect(productsOf(catalogue())).toEqual(["accounts"]);
  const c = catalogue();
  c.apis[1].released = true;
  c.apis.push({ ...c.apis[0], api: "account-information-v2" });
  expect(productsOf(c)).toEqual(["accounts", "payments"]);
});

test("each interface says whether a partner may ask for it and offers a try only where one can call it", () => {
  const tried: string[] = [];
  const view = catalogueView(catalogue(), (api, op) => tried.push(`${api}/${op}`));
  expect(textOf(view.children[0])).toBe("The documents of profile uae-v4: 3 interface(s).");
  expect(textOf(byTest(view, "family-account-information"))).toBe("Product accounts: released, a partner may ask for it.");
  expect(textOf(byTest(view, "family-payment-initiation"))).toBe("Product payments: not released; a partner cannot ask for it yet.");
  expect(textOf(byTest(view, "family-events"))).toBe("The bank calls the partner on this interface; a partner does not call it.");

  const row = byTest(view, "op-account-information-GetAccounts");
  expect(textOf(row)).toBe("GET/open-banking/v4.0/aisp/accountsList the accountsTry it");
  expect(textOf(byTest(view, "op-account-information-GetStatements"))).toContain("not offered to partners");
  expect(textOf(byTest(view, "op-payment-initiation-CreateConsent"))).toBe("POST/open-banking/v4.0/pisp/domestic-payment-consentsAsk for consent (signed body)not released");
  expect(textOf(byTest(view, "op-events-PostEvent"))).toContain("not offered to partners");

  const tries = findAll(view, (n) => String(n.props["data-test"] ?? "").startsWith("try-"));
  expect(tries.map((n) => n.props["data-test"])).toEqual(["try-account-information-GetAccounts"]);
  (tries[0].props.onclick as () => void)();
  expect(tried).toEqual(["account-information/GetAccounts"]);
});
