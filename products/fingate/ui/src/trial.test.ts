import { expect, test } from "vitest";
import { byTest, findAll, textOf } from "./dom.js";
import { fakeFetch, json } from "./fakes.js";
import { curlOf, editsOf, fill, paramsOf, parseHeaders, requestOf, trialView, send, type Sample, type TrialState } from "./trial.js";

// The sample the portal builds for an operation with a path parameter, a required query
// parameter, the partner's token and a signed body.
const SAMPLE: Sample = {
  method: "POST",
  path: "/open-banking/v4.0/aisp/accounts/{AccountId}/statements?fromDate=<fromDate>",
  headers: { authorization: "Bearer <access token>", "x-idempotency-key": "<a key unique to this request>", "Content-Type": "application/json" },
  body: { Data: { Amount: "10.00" } },
};
const TRIAL = "https://trial.bank.example";

test("the parameters of the path and of the query are listed once and filled encoded", () => {
  expect(paramsOf(SAMPLE.path)).toEqual(["AccountId", "fromDate"]);
  expect(paramsOf("/a/{x}/b/{x}")).toEqual(["x"]);
  expect(fill(SAMPLE.path, { AccountId: "acc 1/2", fromDate: "2026-12-01&x=1" })).toBe(
    "/open-banking/v4.0/aisp/accounts/acc%201%2F2/statements?fromDate=2026-12-01%26x%3D1",
  );
});

test("a header line without a colon is a problem and not a header", () => {
  expect(parseHeaders("A: 1\n\n b :  two words \nnot a header\n: empty name")).toEqual({
    headers: { A: "1", b: "two words" },
    problems: ['header line 4 is not "Name: value"', 'header line 5 is not "Name: value"'],
  });
});

test("the request is built from the sample and every placeholder left stops it from being sent", () => {
  const e = editsOf(SAMPLE);
  expect(e).toEqual({
    params: { AccountId: "", fromDate: "" },
    headers: "authorization: Bearer <access token>\nContent-Type: application/json\nx-idempotency-key: <a key unique to this request>",
    body: '{\n  "Data": {\n    "Amount": "10.00"\n  }\n}',
  });
  expect(requestOf(TRIAL, SAMPLE, e).problems).toEqual([
    "give a value for AccountId",
    "give a value for fromDate",
    "replace the placeholder in header authorization",
    "replace the placeholder in header x-idempotency-key",
  ]);
  const done = { params: { AccountId: "a1", fromDate: "2026-12-01" }, headers: "authorization: Bearer partner-tok\nx-idempotency-key: k-1", body: e.body };
  expect(requestOf(TRIAL, SAMPLE, done)).toEqual({
    request: {
      url: "https://trial.bank.example/open-banking/v4.0/aisp/accounts/a1/statements?fromDate=2026-12-01",
      method: "POST",
      headers: { authorization: "Bearer partner-tok", "x-idempotency-key": "k-1" },
      body: '{"Data":{"Amount":"10.00"}}',
    },
    problems: [],
  });
  const broken = requestOf("", SAMPLE, { ...done, body: "{not json" });
  expect(broken.problems).toEqual(["no trial address is configured for this installation", "the body is not JSON"]);
  expect(broken.request.url).toBe("https://<trial address>/open-banking/v4.0/aisp/accounts/a1/statements?fromDate=2026-12-01");
  expect(broken.request.body).toBe("{not json");
});

test("the command line quotes every part so a shell sends the same request", () => {
  expect(curlOf({ url: "https://s.example/a?b=1", method: "POST", headers: { "x-n": "it's" }, body: '{"a":"b\'c"}' })).toBe(
    `curl -X POST 'https://s.example/a?b=1' -H 'x-n: it'\\''s' --data '{"a":"b'\\''c"}'`,
  );
  expect(curlOf({ url: "https://s.example/a", method: "GET", headers: {} })).toBe("curl -X GET 'https://s.example/a'");
});

test("send sends exactly the built request and keeps the answer as text", async () => {
  const f = fakeFetch(() => json(201, { Data: { ConsentId: "c-1" } }));
  const answer = await send(f.fetch, { url: "https://s.example/x", method: "POST", headers: { authorization: "Bearer partner-tok" }, body: "{}" });
  expect(answer).toEqual({ status: 201, body: '{"Data":{"ConsentId":"c-1"}}' });
  expect(f.seen[0].url).toBe("https://s.example/x");
  expect(f.seen[0].method).toBe("POST");
  expect(f.seen[0].headers.get("authorization")).toBe("Bearer partner-tok");
  expect(f.seen[0].body).toBe("{}");
});

function box(over: Partial<TrialState> = {}): TrialState {
  return { api: "account-information", operationId: "GetStatements", sample: SAMPLE, edits: editsOf(SAMPLE), loadError: "", sending: false, answer: null, sendError: "", ...over };
}
const on = { param: () => undefined, edit: () => undefined, send: () => undefined };

test("the console shows the problems, keeps the send button off until none is left, and shows the answer", () => {
  expect(textOf(trialView(TRIAL, null, on))).toBe("Choose an operation in the catalogue and press Try it.");
  expect(textOf(trialView(TRIAL, box({ sample: null }), on))).toBe("Reading account-information GetStatements from the documents.");
  expect(textOf(trialView(TRIAL, box({ loadError: "The request cannot be built from the documents: Refused: no such operation" }), on))).toBe(
    "The request cannot be built from the documents: Refused: no such operation",
  );
  const open = trialView(TRIAL, box(), on);
  expect(byTest(open, "trial-send").props.disabled).toBe(true);
  expect(findAll(byTest(open, "trial-problems"), (n) => n.tag === "li")).toHaveLength(4);
  expect(textOf(byTest(open, "curl"))).toContain("curl -X POST 'https://trial.bank.example/open-banking/v4.0/aisp/accounts//statements?fromDate=' -H 'authorization: Bearer <access token>'");
  expect(textOf(open)).toContain("Sent to https://trial.bank.example with the partner's access token, never with your sign-in.");

  const ready = box({ edits: { params: { AccountId: "a1", fromDate: "d" }, headers: "authorization: Bearer partner-tok", body: "" }, answer: { status: 404, body: "no account" } });
  const view = trialView(TRIAL, ready, on);
  expect(byTest(view, "trial-send").props.disabled).toBe(false);
  expect(findAll(view, (n) => n.props["data-test"] === "trial-problems")).toHaveLength(0);
  expect(textOf(byTest(view, "trial-answer"))).toBe("HTTP 404no account");
  expect(byTest(view, "trial-answer").children[0]).toMatchObject({ props: { class: "error" } });
  expect(byTest(trialView(TRIAL, { ...ready, sending: true }, on), "trial-send").props.disabled).toBe(true);

  const none = trialView("", ready, on);
  expect(textOf(byTest(none, "no-trial"))).toBe("No trial address is configured for this installation; the command below shows the request.");
  expect(byTest(none, "trial-send").props.disabled).toBe(true);
});
