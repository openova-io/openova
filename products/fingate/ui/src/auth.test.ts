import { expect, test } from "vitest";
import { challengeOf, currentSession, discover, finishSignIn, signInURL, signOut } from "./auth.js";
import { loadConfig, parseConfig } from "./config.js";
import { CFG, fakeFetch, json, memory } from "./fakes.js";
import { ApiError, call, describe as describeError } from "./http.js";

const EP = { authorization_endpoint: "https://auth.bank.example/auth", token_endpoint: "https://auth.bank.example/token" };
const BACK = "https://portal.bank.example/";

test("the challenge is the S256 of the verifier (RFC 7636 appendix B)", async () => {
  expect(await challengeOf("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")).toBe("E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM");
});

test("discovery reads both endpoints of the realm and refuses a document without them", async () => {
  const ok = fakeFetch(() => json(200, { ...EP, issuer: CFG.issuer }));
  expect(await discover(CFG, ok.fetch)).toEqual(EP);
  expect(ok.seen[0].url).toBe("https://auth.bank.example/realms/open-banking/.well-known/openid-configuration");
  const half = fakeFetch(() => json(200, { authorization_endpoint: EP.authorization_endpoint }));
  await expect(discover(CFG, half.fetch)).rejects.toThrow("sign-on discovery: endpoints missing");
  const down = fakeFetch(() => json(502, {}));
  await expect(discover(CFG, down.fetch)).rejects.toThrow("sign-on discovery: HTTP 502");
});

test("a sign-in sends the public client with a challenge and trades the code with the remembered verifier", async () => {
  const store = memory();
  const url = new URL(await signInURL(CFG, EP, BACK, store));
  expect(url.origin + url.pathname).toBe(EP.authorization_endpoint);
  expect(url.searchParams.get("client_id")).toBe("fingate-portal");
  expect(url.searchParams.get("response_type")).toBe("code");
  expect(url.searchParams.get("redirect_uri")).toBe(BACK);
  expect(url.searchParams.get("code_challenge_method")).toBe("S256");
  const pending = JSON.parse(store.items.get("fingate-portal.signin") ?? "{}") as { verifier: string; state: string };
  expect(url.searchParams.get("state")).toBe(pending.state);
  expect(url.searchParams.get("code_challenge")).toBe(await challengeOf(pending.verifier));

  const f = fakeFetch(() => json(200, { access_token: "tok-1", expires_in: 300 }));
  const params = new URLSearchParams({ code: "c-1", state: pending.state });
  const session = await finishSignIn(CFG, EP, params, BACK, store, f.fetch, 1_000);
  expect(session).toEqual({ token: "tok-1", expiresAt: 301_000 });
  expect(f.seen[0].url).toBe(EP.token_endpoint);
  expect(f.seen[0].method).toBe("POST");
  const form = f.seen[0].body as URLSearchParams;
  expect(form.get("grant_type")).toBe("authorization_code");
  expect(form.get("code")).toBe("c-1");
  expect(form.get("code_verifier")).toBe(pending.verifier);
  expect(form.get("client_id")).toBe("fingate-portal");
  expect(store.items.has("fingate-portal.signin")).toBe(false);
  expect(currentSession(store, 300_999)).toEqual(session);
  expect(currentSession(store, 301_000)).toBeNull();
  signOut(store);
  expect(currentSession(store, 2_000)).toBeNull();
});

test("an answer with another state is refused and the verifier is not kept for a second try", async () => {
  const store = memory();
  await signInURL(CFG, EP, BACK, store);
  const f = fakeFetch(() => json(200, { access_token: "tok-1", expires_in: 300 }));
  const params = new URLSearchParams({ code: "c-1", state: "someone-else" });
  await expect(finishSignIn(CFG, EP, params, BACK, store, f.fetch, 0)).rejects.toThrow("sign-on: the answer does not belong to this tab");
  expect(f.seen).toHaveLength(0);
  expect(store.items.has("fingate-portal.signin")).toBe(false);
});

test("a token answer without a token or a lifetime stores no session", async () => {
  const store = memory();
  await signInURL(CFG, EP, BACK, store);
  const state = (JSON.parse(store.items.get("fingate-portal.signin") ?? "{}") as { state: string }).state;
  const f = fakeFetch(() => json(200, { access_token: "tok-1" }));
  await expect(finishSignIn(CFG, EP, new URLSearchParams({ code: "c", state }), BACK, store, f.fetch, 0)).rejects.toThrow("sign-on: no access token");
  expect(currentSession(store, 0)).toBeNull();
});

test("the settings need an issuer address and a client id; the trial address may be empty", async () => {
  expect(parseConfig({ issuer: "https://auth.bank.example/realms/open-banking/", clientId: "fingate-portal", trialUrl: "https://trial.bank.example/" })).toEqual(CFG);
  expect(parseConfig({ issuer: CFG.issuer, clientId: "p" }).trialUrl).toBe("");
  expect(() => parseConfig({ issuer: "auth.bank.example", clientId: "p" })).toThrow("the portal settings: issuer is not an address");
  expect(() => parseConfig({ issuer: CFG.issuer, clientId: "" })).toThrow("the portal settings: clientId is missing");
  expect(() => parseConfig({ issuer: CFG.issuer, clientId: "p", trialUrl: "ftp://x" })).toThrow("the portal settings: trialUrl is not an address");
  const f = fakeFetch(() => json(200, CFG));
  expect(await loadConfig(f.fetch)).toEqual(CFG);
  expect(f.seen[0].url).toBe("/portal/v1/config");
  expect(f.seen[0].headers.has("Authorization")).toBe(false);
});

test("a refused call carries the sentence and every broken rule of the portal", async () => {
  const f = fakeFetch(() => json(422, { error: "the request breaks 2 rule(s)", errors: ["choose at least one product", 7, "give a certificate request or a certificate"] }));
  const err = await call(f.fetch, () => "tok-9", "/portal/v1/requests", { method: "POST" }).catch((e: unknown) => e);
  expect(err).toBeInstanceOf(ApiError);
  const api = err as ApiError;
  expect(api.status).toBe(422);
  expect(api.sentence).toBe("the request breaks 2 rule(s)");
  expect(api.rules).toEqual(["choose at least one product", "give a certificate request or a certificate"]);
  expect(describeError(api)).toBe("Refused: the request breaks 2 rule(s)");
  expect(f.seen[0].headers.get("Authorization")).toBe("Bearer tok-9");
  const bare = fakeFetch(() => new Response("upstream down", { status: 503 }));
  const plain = (await call(bare.fetch, () => "t", "/x").catch((e: unknown) => e)) as ApiError;
  expect(plain.sentence).toBe("the portal answered HTTP 503");
  expect(describeError(new Error("boom"))).toBe("boom");
});
