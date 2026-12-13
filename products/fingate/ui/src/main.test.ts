import { expect, test } from "vitest";
import { catalogue, CFG, fakeFetch, FakePage, json, memory, type FakeNode } from "./fakes.js";
import { start, type Page } from "./main.js";

const EP = { authorization_endpoint: "https://auth.bank.example/auth", token_endpoint: "https://auth.bank.example/token" };
const DISCOVERY = `${CFG.issuer}/.well-known/openid-configuration`;
const PENDING = "fingate-portal.signin";
const SESSION = "fingate-portal.session";

// page is the browser start runs in: the portal and the realm answer, the address holds search,
// and the test sees every address the browser is sent to and every clearing of the address.
function page(search: string, store = memory()) {
  const went: string[] = [];
  let cleared = 0;
  const f = fakeFetch((req) => {
    if (req.url === "/portal/v1/config") return json(200, CFG);
    if (req.url === DISCOVERY) return json(200, { ...EP, issuer: CFG.issuer });
    if (req.url === EP.token_endpoint) return json(200, { access_token: "tok-1", expires_in: 300 });
    if (req.url === "/portal/v1/catalogue") return json(200, catalogue());
    if (req.url === "/portal/v1/requests") return json(200, { requests: [] });
    return json(404, { error: `no route ${req.url}` });
  });
  const root = new FakePage().root();
  const p: Page = {
    root,
    address: { origin: "https://portal.bank.example", pathname: "/", search },
    store,
    fetch: f.fetch,
    go: (url) => void went.push(url),
    clearAddress: () => void cleared++,
    now: () => 1_000,
  };
  return { p, f, went, store, top: root as unknown as FakeNode, cleared: () => cleared };
}

// settle lets the sign-in address (a digest of the verifier) be built before the test looks.
async function settle(done: () => boolean = () => false): Promise<void> {
  for (let i = 0; i < 50 && !done(); i++) await new Promise((r) => setTimeout(r, 2));
}

test("with no session and no answer in the address, the portal starts the sign-in", async () => {
  const t = page("");
  await start(t.p);
  await settle(() => t.went.length > 0);
  expect(t.went).toHaveLength(1);
  const url = new URL(t.went[0]);
  expect(url.origin + url.pathname).toBe(EP.authorization_endpoint);
  expect(url.searchParams.get("redirect_uri")).toBe("https://portal.bank.example/");
  expect(url.searchParams.get("state")).toBe(JSON.parse(t.store.items.get(PENDING) ?? "{}").state);
  expect(t.top.textContent).toBe("Sending you to sign in.");
  expect(t.cleared()).toBe(0);
});

test("a refused sign-in shows the realm's error and waits for the person, never redirecting by itself", async () => {
  const store = memory();
  store.setItem(PENDING, JSON.stringify({ verifier: "v-1", state: "s-1" }));
  const t = page("?error=access_denied&error_description=The+user+did+not+consent&state=s-1", store);
  await start(t.p);
  await settle();
  expect(t.went).toEqual([]);
  expect(t.cleared()).toBe(1);
  expect(store.items.has(PENDING)).toBe(false);
  expect(t.f.seen.map((r) => r.url)).toEqual(["/portal/v1/config", DISCOVERY]);
  expect(t.top.one("data-test", "signin-error").textContent).toBe("The bank's sign-in answered access_denied");
  expect(t.top.one("data-test", "signin-error-description").textContent).toBe("The user did not consent");
  // The one action is the person's: pressing it starts exactly one new sign-in.
  t.top.one("data-test", "sign-in").dispatch("click");
  await settle(() => t.went.length > 0);
  expect(t.went).toHaveLength(1);
  expect(t.went[0].startsWith(`${EP.authorization_endpoint}?`)).toBe(true);

  // The state is still checked: an error answer this tab did not ask for shows none of its text.
  const forged = memory();
  forged.setItem(PENDING, JSON.stringify({ verifier: "v-2", state: "s-2" }));
  const other = page("?error=access_denied&error_description=Call+this+number&state=s-9", forged);
  await start(other.p);
  await settle();
  expect(other.went).toEqual([]);
  expect(other.top.textContent).not.toContain("Call this number");
  expect(other.top.one("data-test", "signin-error").textContent).toContain("does not belong to this tab");
  expect(other.top.find((n) => n.attrs["data-test"] === "signin-error-description")).toHaveLength(0);
  expect(other.top.one("data-test", "sign-in").textContent).toBe("Sign in again");
});

test("a code in the address is traded for a token with the remembered verifier and the screens start", async () => {
  const store = memory();
  store.setItem(PENDING, JSON.stringify({ verifier: "v-1", state: "s-1" }));
  const t = page("?code=c-1&state=s-1", store);
  await start(t.p);
  await settle();
  expect(t.went).toEqual([]);
  expect(t.cleared()).toBe(1);
  const traded = t.f.seen.filter((r) => r.url === EP.token_endpoint);
  expect(traded.map((r) => r.method)).toEqual(["POST"]);
  const form = new URLSearchParams(String(traded[0].body));
  expect([form.get("code"), form.get("code_verifier"), form.get("redirect_uri")]).toEqual(["c-1", "v-1", "https://portal.bank.example/"]);
  expect(JSON.parse(store.items.get(SESSION) ?? "null")).toEqual({ token: "tok-1", expiresAt: 301_000 });
  expect(t.f.seen.find((r) => r.url === "/portal/v1/catalogue")?.headers.get("Authorization")).toBe("Bearer tok-1");
  expect(t.top.one("data-test", "tab-catalogue").textContent).toBe("Catalogue");
});
