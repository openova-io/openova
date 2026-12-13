// Fakes the tests share: a fetch that records each call and answers from a function, the settings
// of one installation, a catalogue as the portal serves it, a session storage in memory, and a page
// small enough for the tests. Only the tests import it; the build leaves it out.

import type { Store } from "./auth.js";
import type { Catalogue } from "./catalogue.js";
import type { Config } from "./config.js";

// memory is a tab's session storage that the test can read.
export function memory(): Store & { items: Map<string, string> } {
  const items = new Map<string, string>();
  return {
    items,
    getItem: (k) => items.get(k) ?? null,
    setItem: (k, v) => void items.set(k, v),
    removeItem: (k) => void items.delete(k),
  };
}

export interface Seen {
  url: string;
  method: string;
  headers: Headers;
  body: BodyInit | null | undefined;
}

export function fakeFetch(answer: (req: Seen, n: number) => Response | Promise<Response>): { fetch: typeof fetch; seen: Seen[] } {
  const seen: Seen[] = [];
  const f = async (input: RequestInfo | URL, init: RequestInit = {}): Promise<Response> => {
    const req = { url: String(input), method: init.method ?? "GET", headers: new Headers(init.headers), body: init.body };
    seen.push(req);
    return answer(req, seen.length - 1);
  };
  return { fetch: f as typeof fetch, seen };
}

export function json(status: number, body: unknown, headers: Record<string, string> = {}): Response {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json", ...headers } });
}

export const CFG: Config = {
  issuer: "https://auth.bank.example/realms/open-banking",
  clientId: "fingate-portal",
  trialUrl: "https://trial.bank.example",
};

// catalogue is two partner interfaces, one of them not released here, and one the bank calls.
export function catalogue(): Catalogue {
  return {
    profile: "uae-v4",
    apis: [
      {
        api: "account-information",
        title: "Account information",
        version: "v4.0",
        family: "accounts",
        released: true,
        server: "/open-banking/v4.0/aisp",
        operations: [
          { operationId: "GetAccounts", method: "GET", path: "/accounts", summary: "List the accounts", signed: false, offered: true },
          { operationId: "GetStatements", method: "GET", path: "/accounts/{AccountId}/statements", summary: "Statements", signed: false, offered: false },
        ],
      },
      {
        api: "payment-initiation",
        title: "Payment initiation",
        version: "v4.0",
        family: "payments",
        released: false,
        server: "/open-banking/v4.0/pisp",
        operations: [{ operationId: "CreateConsent", method: "POST", path: "/domestic-payment-consents", summary: "Ask for consent", signed: true, offered: true }],
      },
      {
        api: "events",
        title: "Event notifications",
        version: "v4.0",
        family: "",
        released: true,
        server: "/open-banking/v4.0/events",
        operations: [{ operationId: "PostEvent", method: "POST", path: "/event-notifications", summary: "The bank posts an event", signed: true, offered: false }],
      },
    ],
  };
}

// A page close enough to a browser's for what dom.ts does: an element keeps its children,
// attributes, listeners and the value typed into it.
export class FakeNode {
  parentNode: FakeNode | null = null;
  readonly childNodes: FakeNode[] = [];
  readonly attrs: Record<string, string> = {};
  readonly listeners: Record<string, ((e: unknown) => void)[]> = {};
  value = "";
  checked = false;
  constructor(
    readonly ownerDocument: FakePage,
    readonly nodeType: number,
    readonly tagName: string,
    public nodeValue: string | null,
  ) {}
  appendChild(c: FakeNode): FakeNode {
    return this.insertBefore(c, null);
  }
  insertBefore(c: FakeNode, ref: FakeNode | null): FakeNode {
    if (c.parentNode) c.parentNode.removeChild(c);
    this.childNodes.splice(ref ? this.childNodes.indexOf(ref) : this.childNodes.length, 0, c);
    c.parentNode = this;
    return c;
  }
  removeChild(c: FakeNode): FakeNode {
    this.childNodes.splice(this.childNodes.indexOf(c), 1);
    c.parentNode = null;
    return c;
  }
  setAttribute(k: string, v: string): void {
    this.attrs[k] = v;
  }
  removeAttribute(k: string): void {
    delete this.attrs[k];
  }
  addEventListener(type: string, fn: (e: unknown) => void): void {
    (this.listeners[type] ??= []).push(fn);
  }
  dispatch(type: string): void {
    for (const fn of this.listeners[type] ?? []) fn({ type, target: this, currentTarget: this });
  }
  get textContent(): string {
    return this.nodeType === 3 ? (this.nodeValue ?? "") : this.childNodes.map((c) => c.textContent).join("");
  }
  // one is the one element under this one with the attribute k equal to v.
  one(k: string, v: string): FakeNode {
    const found = this.find((n) => n.attrs[k] === v);
    if (found.length !== 1) throw new Error(`${k}=${v}: ${found.length} elements`);
    return found[0];
  }
  find(match: (n: FakeNode) => boolean): FakeNode[] {
    const own: FakeNode[] = match(this) ? [this] : [];
    return own.concat(...this.childNodes.map((c) => c.find(match)));
  }
}

export class FakePage {
  createElement(tag: string): FakeNode {
    return new FakeNode(this, 1, tag.toUpperCase(), null);
  }
  createTextNode(text: string): FakeNode {
    return new FakeNode(this, 3, "#text", text);
  }
  root(): HTMLElement {
    return this.createElement("div") as unknown as HTMLElement;
  }
}
