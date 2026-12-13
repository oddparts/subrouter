const origin = "https://subrouter.loreland.org";
const interfaces = new Map([
  ["openai-completions", ["chat", "/c/openai"]],
  ["openai-responses", ["responses", "/c/openai"]],
  ["anthropic-messages", ["messages", "/c/anthropic"]],
]);

export async function registerV2(pi, read) {
  if (!(await read("/_subrouter/health")).api_v2) throw Error("Subrouter v2 is not available");
  const report = process.env.PI_V2_CANARY_REPORT === "1";
  if (report) {
    const { accounts } = await read("/api/v2/usage");
    const supported = accounts.filter(a => a.models?.length).length;
    console.log("V2 initial usage " + JSON.stringify({accounts:accounts.length, accountsWithModels:supported}));
  }
  const { data, partial } = await read("/api/v2/models");
  const { accounts } = await read("/api/v2/usage");
  if (!accounts.length || accounts.some(a => !/^[0-9abcdefghjkmnpqrstvwxyz]{8}$/.test(a.id) || !Array.isArray(a.windows))) {
    throw Error("Invalid v2 usage inventory");
  }
  if (!data.length || new Set(data.map(m => m.id)).size !== data.length) throw Error("Invalid model inventory");
  if (process.env.PI_V2_CANARY_WINDOWS === "1") {
    const catalog = await read("/v1/models?client_version=0.177.3");
    console.log("V2 windows " + JSON.stringify(codexWindows(data, catalog.models)));
  }
  if (report) {
    const summary = summarize(data, accounts);
    console.log("V2 coverage " + JSON.stringify({partial, pools:coverage(data, accounts)}));
    const spec = await read("/api/v2/openapi.json");
    const capabilities = await read("/api/v2/capabilities");
    const advertised = capabilities.operations.map(op => op.split(" ")[1]);
    if (advertised.some(path=>!spec.paths[path])) throw Error("unpublished operation");
    console.log("V2 report " + JSON.stringify({...summary, paths:Object.keys(spec.paths).length}));
  }
  if (process.env.PI_V2_CANARY_CHAT === "1") {
    for (const model of ["k3","qwen4-max"]) console.log("V2 chat " + JSON.stringify(await probeChat(model,accounts)));
  }
  for (const [api, [suffix, base]] of interfaces) {
    const models = data.filter(m => m.api === api).map(m => {
      if (m.base_path !== base) throw Error("unexpected SDK base");
      return {
        id: m.id, name: m.display_name || m.id, reasoning: Boolean(m.thinking_levels?.length),
        input: m.images ? ["text", "image"] : ["text"],
        contextWindow: m.context_window ?? 8192, maxTokens: Math.min(1024, m.max_output_tokens ?? 1024),
        cost: {input:0, output:0, cacheRead:0, cacheWrite:0},
        ...(suffix === "chat" ? {compat:m.settings} : {}),
      };
    });
    if (models.length) pi.registerProvider("subrouter-v2-" + suffix, {
      api, baseUrl: origin + "/api/v2" + base, authHeader:true, apiKey:"$SUBROUTER_TOKEN", models,
    });
  }
}

export default async function (pi) {
  await registerV2(pi, async path => {
    const response = await fetch(origin + path, {
      redirect:"error", signal:AbortSignal.timeout(15000),
      headers: path.startsWith("/_subrouter/") ? {} : {
        Authorization:"Bearer " + process.env.SUBROUTER_TOKEN,
        ...(path.startsWith("/v1/") ? {"User-Agent":"codex_cli_rs/0.177.3"} : {}),
      },
    });
    if (!response.ok) throw Error("Subrouter canary received HTTP " + response.status);
    if (path === "/api/v2/openapi.json") {
      const { createHash } = await import("node:crypto");
      const { readFileSync } = await import("node:fs");
      const data = await response.text();
      const expected=readFileSync(new URL("../internal/proxy/v2.openapi.json", import.meta.url),"utf8");
      if(data !== expected) throw Error("Live schema differs from checkout");
      console.log("V2 schema " + createHash("sha256").update(data).digest("hex"));
      return JSON.parse(data);
    }
    return response.json();
  });
}

export function codexWindows(data, models) {
  const windows = new Map(data.map(m => [m.id, m.context_window]));
  return models.filter(m => m.visibility === "list" && windows.has(m.slug)).map(m => ({
    id:m.slug, default:m.context_window, max:m.max_context_window, v2:windows.get(m.slug),
  }));
}

export function coverage(data, accounts) {
  return accounts.map(a => ({
    pool:a.pool, state:a.state, models:a.models?.length ?? null,
    windows:a.windows.map(w => w.seconds ?? w.unit),
    quota:data.filter(m => m.quota?.some(q => q.account_id === a.id && q.remaining_percent != null)).length,
  }));
}

export function summarize(data, accounts) {
  const windows = accounts.flatMap(a => a.windows);
  return {
    models:data.length, accounts:accounts.length,
    accountsWithModels:accounts.filter(a => a.models?.length).length,
    uniqueAccounts:new Set(accounts.map(a => a.id)).size,
    windows:windows.length, readings:windows.reduce((n,w) => n+(w.readings?.length ?? 0),0),
    astra:data.filter(m => m.id === "gpt-6.3-astra").length,
    preview:data.filter(m => /^qwen4(\.0)?-max-preview$/.test(m.id)).length,
    previewAlias:data.some(m => m.id === "qwen4-max" &&
      ["qwen4-max-preview","qwen4.0-max-preview"].every(id => m.aliases?.includes(id))),
    qwen:accounts.filter(a => ["qwen","qwen-token","qwen-oauth"].includes(a.pool)).map(a => ({
      pool:a.pool, state:a.state, supportsMax:a.models?.includes("qwen4-max") ?? null,
      windows:a.windows.map(({remaining,unit,reset_at})=>({remaining,unit,reset_at})),
    })),
  };
}

export async function probeChat(model, accounts, send = fetch) {
  const res = await send(origin + "/api/v2/c/openai/chat/completions", {
    method:"POST", redirect:"error", signal:AbortSignal.timeout(60000),
    headers:{Authorization:"Bearer " + process.env.SUBROUTER_TOKEN,"Content-Type":"application/json","X-Subrouter-Session":"canary-"+crypto.randomUUID()},
    body:JSON.stringify({model,stream:true,max_tokens:256,stream_options:{include_usage:true},messages:[{role:"user",content:"Reply only PONG"}]}),
  });
  if(!res.ok){
    const failure = await res.json().catch(()=>({}));
    return {model,status:res.status,code:failure.error?.code,retry:Number(res.headers.get("Retry-After")),cost:failure.subrouter?.cost?.kind};
  }
  const lines=(await res.text()).split(/\r?\n/).filter(line=>line.startsWith("data:")).map(line=>line.slice(5).trim());
  const done=lines.pop()==="[DONE]";
  const events=lines.map(line=>JSON.parse(line));
  const receipt=events.at(-1)?.subrouter;
  const id=res.headers.get("X-Subrouter-Account-ID");
  const matched=Boolean(id && receipt?.account_id===id && accounts.some(a=>a.id===id && a.models?.includes(model)));
  const pong=events.map(e=>e.choices?.[0]?.delta?.content??"").join("").trim()==="PONG";
  const cost=receipt?.cost?.kind;
  return {model,status:res.status,pong,done,matched,cost,complete:done&&matched&&pong&&Boolean(cost)};
}
