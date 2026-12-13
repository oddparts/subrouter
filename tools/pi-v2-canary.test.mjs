import test from "node:test";
import assert from "node:assert/strict";
import { codexWindows, coverage, registerV2 } from "./pi-v2-canary.mjs";

test("the canary checks the server version before requesting v2", async () => {
  let calls = 0;
  await assert.rejects(registerV2({}, async path => {
    assert.equal(path, "/_subrouter/health");
    calls++;
    return { api_v2: false };
  }), /not available/);
  assert.equal(calls, 1);
});

test("the installed client gets native SDK bases and the registered chat flags", async () => {
  const registrations = new Map();
  const pi = { registerProvider: (name, cfg) => registrations.set(name, cfg) };
  const data = [
    { id: "k3", api: "openai-completions", base_path: "/c/openai", settings: {supportsDeveloperRole:false} },
    { id: "gpt-6.3-astra", api: "openai-responses", base_path: "/c/openai", settings: {body:{store:false}} },
    { id: "claude-test", api: "anthropic-messages", base_path: "/c/anthropic", settings: {} },
  ];
  const read = async path => {
    if (path === "/_subrouter/health") return {api_v2:true};
    if (path === "/api/v2/models") return {data};
    if (path === "/api/v2/usage") return {accounts:[{id:"k7m4xp2n",state:"serving",models:["k3"],windows:[]}]};
    throw Error("unexpected path");
  };
  await registerV2(pi, read);
  assert.equal(registrations.size,3);
  assert.equal(registrations.get("subrouter-v2-chat").models[0].compat.supportsDeveloperRole,false);
  assert.equal(registrations.get("subrouter-v2-responses").api,"openai-responses");
  assert.equal(registrations.get("subrouter-v2-messages").baseUrl,"https://subrouter.loreland.org/api/v2/c/anthropic");
  data[0].base_path="//invalid.example";
  await assert.rejects(registerV2(pi,read),/unexpected SDK/);
});

test("usage report matches native IDs without exposing identities", async () => {
  const { summarize } = await import("./pi-v2-canary.mjs");
  const accounts = [{id:"k7m4xp2n",state:"serving",pool:"qwen-token",models:["qwen4-max"],windows:[{id:"weekly",remaining:0,unit:"percentage_point",reset_at:"2026-12-15T00:00:00Z",readings:[{}]}]}];
  const report = summarize([{id:"qwen4-max",aliases:["qwen4-max-preview","qwen4.0-max-preview"]},{id:"gpt-6.3-astra"}],accounts);
  assert.equal(report.accounts,1);
  assert.equal(report.accountsWithModels,1);
  assert.equal(report.previewAlias,true);
  assert.equal(report.readings,1);
  assert.equal(report.astra,1);
  assert.equal(report.qwen[0].windows[0].remaining,0);
  assert.ok(!JSON.stringify(report).includes(accounts[0].id));
});

test("a quota refusal reports a retry time without retrying",async()=>{
  const { probeChat } = await import("./pi-v2-canary.mjs");
  let calls=0;
  const result=await probeChat("qwen4-max",[],async()=>{
    calls++;
    return Response.json({error:{code:"insufficient_quota"},subrouter:{account_id:null,cost:{kind:"no_charge"}}},{status:429,headers:{"Retry-After":"123"}});
  });
  assert.equal(result.retry,123);
  assert.equal(result.code,"insufficient_quota");
  assert.equal(calls,1);
});

test("a native answer must have matching terminal identity, cost and content",async()=>{
  const {probeChat}=await import("./pi-v2-canary.mjs");
  const respond=async()=>new Response('data: {"choices":[{"delta":{"content":"PONG"}}]}\n\ndata: {"choices":[],"subrouter":{"account_id":"k7m4xp2n","cost":{"kind":"unknown"}}}\n\ndata: [DONE]\n\n',{headers:{"X-Subrouter-Account-ID":"k7m4xp2n"}});
  assert.equal((await probeChat("k3",[{id:"k7m4xp2n",models:["k3"]}],respond)).complete,true);
  assert.equal((await probeChat("k3",[],respond)).complete,false);
});

test("report the default and maximum for visible Codex models in v2", () => {
  const data = [{id:"astra",context_window:872000}];
  const upstream = [
    {slug:"astra",visibility:"list",context_window:272000,max_context_window:872000},
    {slug:"private",visibility:"hide",context_window:1000},
  ];
  assert.deepEqual(codexWindows(data,upstream),[{id:"astra",default:272000,max:872000,v2:872000}]);
});

test("coverage counts measured quota including zero without printing identities", () => {
  const accounts = [{id:"private", pool:"codex",state:"serving",models:["a","b"],windows:[{seconds:18000}]}];
  const data = [0,null].map(remaining_percent => ({quota:[{account_id:"private",remaining_percent}]}));
  assert.deepEqual(coverage(data, accounts),[{pool:"codex",state:"serving",models:2,windows:[18000],quota:1}]);
});
