// The entry point in the browser: settings, sign-on against the open-banking realm, then the screens.

import { createApp } from "./app.js";
import { currentSession, discover, finishSignIn, refusalOf, signInURL, signOut, type Refusal, type Session, type Store } from "./auth.js";
import { loadConfig } from "./config.js";
import { h, mount, type VNode } from "./dom.js";
import type { Fetch } from "./http.js";

// Page is what start needs of the browser; the test gives its own.
export interface Page {
  root: HTMLElement;
  address: { origin: string; pathname: string; search: string };
  store: Store;
  fetch: Fetch;
  go: (url: string) => void; // sends the browser to another address
  clearAddress: () => void; // takes the realm's answer out of the address
  now: () => number;
}

// refusedView says why the realm refused the sign-in and offers one action, which the person takes.
function refusedView(said: Refusal | null, signIn: () => void): VNode {
  return h(
    "section",
    { "data-test": "signin-refused" },
    h("h1", null, "The sign-in was refused"),
    said
      ? [
          h("p", { "data-test": "signin-error" }, "The bank's sign-in answered ", h("code", null, said.error)),
          said.description !== "" ? h("p", { "data-test": "signin-error-description" }, said.description) : null,
        ]
      : h("p", { "data-test": "signin-error" }, "The sign-in answer does not belong to this tab, so the portal does not show it."),
    h("button", { class: "primary", "data-test": "sign-in", onclick: signIn }, "Sign in again"),
  );
}

export async function start(p: Page): Promise<void> {
  const redirect = `${p.address.origin}${p.address.pathname}`;
  const cfg = await loadConfig(p.fetch);
  const endpoints = await discover(cfg, p.fetch);
  const params = new URLSearchParams(p.address.search);
  const signIn = (): void => {
    signOut(p.store);
    void signInURL(cfg, endpoints, redirect, p.store).then(p.go);
  };
  if (params.has("error")) {
    // The realm refused the sign-in. Its answer leaves the address and the page says why; only the
    // person starts a new sign-in, so a realm that keeps refusing never turns into a redirect loop.
    p.clearAddress();
    const said = refusalOf(params, p.store);
    mount(p.root, () => refusedView(said, signIn));
    return;
  }
  let session: Session | null = currentSession(p.store, p.now());
  if (params.has("code")) {
    // The code leaves the address first: a reload after a refused answer starts a new sign-in.
    p.clearAddress();
    session = await finishSignIn(cfg, endpoints, params, redirect, p.store, p.fetch, p.now());
  }
  if (!session) {
    mount(p.root, () => h("p", null, "Sending you to sign in."));
    signIn();
    return;
  }
  const token = session.token;
  let redraw = (): void => {};
  const app = createApp({ fetch: p.fetch, token: () => token, cfg, redraw: () => redraw(), signIn });
  redraw = mount(p.root, app.view);
  await app.actions.start();
}

// A test imports start without a page; in the browser the page is the window's.
const root = typeof document === "undefined" ? null : document.getElementById("app");
if (root) {
  start({
    root,
    address: location,
    store: window.sessionStorage,
    fetch: fetch.bind(window),
    go: (url) => location.assign(url),
    clearAddress: () => history.replaceState(null, "", location.pathname),
    now: () => Date.now(),
  }).catch((err: unknown) => {
    root.textContent = `The portal cannot start: ${err instanceof Error ? err.message : String(err)}`;
  });
}
