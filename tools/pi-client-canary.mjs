import assert from 'node:assert/strict';
import { once } from 'node:events';
import { constants } from 'node:fs';
import { access, mkdtemp, mkdir, readFile, readdir, realpath, rm, writeFile } from 'node:fs/promises';
import { randomUUID } from 'node:crypto';
import { createServer } from 'node:http';
import { spawn } from 'node:child_process';
import { networkInterfaces } from 'node:os';
import { join } from 'node:path';
import { parseArgs } from 'node:util';

const { values: options } = parseArgs({ options: {
  'pi-checkout': { type: 'string' },
  subrouter: { type: 'string' },
  scratch: { type: 'string' },
  account: { type: 'string', default: 'setup' },
  help: { type: 'boolean' },
} });
if (options.help) {
  console.log('Usage: node tools/pi-client-canary.mjs --pi-checkout DIR --subrouter FILE --scratch DIR [--account setup|api-key]');
  process.exit(0);
}

assert(options['pi-checkout'] && options.subrouter && options.scratch, 'Specify --pi-checkout, --subrouter and --scratch.');
assert(['setup', 'api-key'].includes(options.account), 'Choose --account setup or --account api-key.');
assert(Object.values(networkInterfaces()).flat().every(link => link.internal), 'Run this canary in an isolated network namespace with only loopback, for example Podman --network none.');
const [major, minor] = process.versions.node.split('.').map(Number);
assert(major > 22 || (major === 22 && minor >= 19), 'The Pi canary requires Node 22.19 or newer.');

const checkout = await realpath(options['pi-checkout']);
const binary = await realpath(options.subrouter);
const scratch = await realpath(options.scratch);
const piPackage = join(checkout, 'node_modules/@earendil-works/pi-coding-agent');
const cli = join(piPackage, 'dist/bundle/cli.js');
const [harness, pi] = await Promise.all([
  readFile(join(checkout, 'package.json'), 'utf8').then(JSON.parse),
  readFile(join(piPackage, 'package.json'), 'utf8').then(JSON.parse),
  access(cli, constants.R_OK),
  access(binary, constants.X_OK),
]);
assert(harness.pi?.extensions?.length && pi.name === '@earendil-works/pi-coding-agent', 'Pass a full Pi harness checkout with its declared dependencies already present.');
console.log(`Pi ${pi.version}, Node ${process.versions.node}, ${options.account} fixture`);

const model = 'claude-sonnet-4-6';
const toolCallID = 'toolu_pi_fabric';
const toolProof = 'pi-fabric-tool-canary';
const root = await mkdtemp(join(scratch, 'pi-canary-'));
const home = `${root}/home`;
const agent = `${home}/agent`;
const work = `${root}/work`;
const admin = randomUUID();
const setup = options.account === 'setup';
const upstreamKey = `${setup ? 'sk-ant-oat01' : 'sk-ant-api03'}-${randomUUID()}`;
const secrets = [admin, upstreamKey];
const calls = [];
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));

function safe(text) {
  return secrets.reduce((value, secret) => value.replaceAll(secret, '[redacted]'), String(text));
}

function sendJSON(res, status, body) {
  res.writeHead(status, { 'content-type': 'application/json' });
  res.end(JSON.stringify(body));
}

function hasContent(value, wanted) {
  return JSON.stringify(value).includes(wanted);
}

async function stream(res, body, result) {
  const emit = (type, event) => res.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...event })}\n\n`);
  res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' });
  emit('message_start', { message: { id: `msg_${randomUUID()}`, type: 'message', role: 'assistant', model: body.model, content: [], stop_reason: null, stop_sequence: null, usage: { input_tokens: 12, output_tokens: 0 } } });
  if (result.tool) {
    emit('content_block_start', { index: 0, content_block: { type: 'tool_use', id: toolCallID, name: result.tool, input: {} } });
    emit('content_block_delta', { index: 0, delta: { type: 'input_json_delta', partial_json: JSON.stringify({ code: `return ${JSON.stringify(toolProof)};` }) } });
  } else {
    emit('content_block_start', { index: 0, content_block: { type: 'text', text: '' } });
    for (const delta of result.parts) {
      emit('content_block_delta', { index: 0, delta: { type: 'text_delta', text: delta } });
      await sleep(120);
    }
  }
  emit('content_block_stop', { index: 0 });
  emit('message_delta', { delta: { stop_reason: result.tool ? 'tool_use' : 'end_turn', stop_sequence: null }, usage: { output_tokens: 4 } });
  emit('message_stop', {});
  res.end();
}

const upstream = createServer(async (req, res) => {
  try {
    const path = new URL(req.url, 'http://127.0.0.1').pathname;
    if (req.method === 'GET' && path === '/v1/models') {
      calls.push({ name: 'catalog' });
      sendJSON(res, 200, { data: [{ type: 'model', id: model, display_name: 'Pi Claude Canary', created_at: '2026-01-01T00:00:00Z' }], has_more: false, first_id: model, last_id: model });
      return;
    }
    if (req.method !== 'POST' || path !== '/v1/messages') {
      sendJSON(res, 404, { error: { message: 'fixture path unavailable' } });
      return;
    }
    const raw = [];
    for await (const chunk of req) raw.push(chunk);
    const body = JSON.parse(Buffer.concat(raw));
    const auth = req.headers['x-api-key'] === upstreamKey || req.headers.authorization === `Bearer ${upstreamKey}`;
    if (!auth) {
      calls.push({ name: 'bad-upstream-auth' });
      sendJSON(res, 401, { type: 'error', error: { type: 'authentication_error', message: 'fixture upstream auth failed' } });
      return;
    }
    const last = body.messages.at(-1);
    if (hasContent(last, 'pi-quota-marker')) {
      calls.push({ name: 'quota', model: body.model });
      res.setHeader('retry-after', '1');
      res.setHeader('anthropic-ratelimit-unified-status', 'rejected');
      sendJSON(res, 429, { type: 'error', error: { type: 'rate_limit_error', message: 'pi fixture quota exhausted' } });
      return;
    }
    if (hasContent(last, 'pi-resume-marker')) {
      const history = body.messages.slice(0, -1);
      const resumed = history.some(message => message.role === 'user' && hasContent(message, 'pi-stream-marker')) &&
        history.some(message => message.role === 'assistant' && hasContent(message, 'pi stream ready'));
      calls.push({ name: 'resume', model: body.model, resumed });
      await stream(res, body, { parts: resumed ? ['pi history ', 'resumed'] : ['pi missing history'] });
      return;
    }
    if (Array.isArray(last.content) && last.content.some(block =>
      block.type === 'tool_result' && block.tool_use_id === toolCallID && !block.is_error && hasContent(block.content, toolProof))) {
      calls.push({ name: 'tool-result', model: body.model });
      await stream(res, body, { parts: ['pi tool ', 'confirmed'] });
      return;
    }
    if (hasContent(last, 'pi-tool-marker')) {
      const fabric = body.tools?.find(tool => tool.name === 'fabric_exec');
      calls.push({ name: 'tool', model: body.model, fabric: !!fabric });
      if (!fabric) {
        sendJSON(res, 400, { type: 'error', error: { type: 'invalid_request_error', message: 'Pi did not include the fabric_exec tool' } });
        return;
      }
      await stream(res, body, { tool: fabric.name });
      return;
    }
    calls.push({ name: 'stream', model: body.model, stream: body.stream });
    await stream(res, body, { parts: ['pi stream ', 'ready'] });
  } catch (error) {
    console.error(safe(error.message));
    if (!res.headersSent) sendJSON(res, 500, { error: { message: 'fixture handler failed' } });
    else res.destroy();
  }
});

await Promise.all([mkdir(agent, { recursive: true }), mkdir(work), mkdir(`${root}/scratch`), mkdir(`${root}/sr-home`), mkdir(`${root}/state`), mkdir(`${root}/sessions`)]);
await mkdir(`${agent}/extensions/pi-permission-system`, { recursive: true });
await writeFile(`${agent}/extensions/pi-permission-system/config.json`, JSON.stringify({ permission: { '*': 'deny', fabric_exec: 'allow' } }));
await writeFile(`${agent}/settings.json`, JSON.stringify({ packages: [checkout], radiusIntroShown: true, quietStartup: 'header', retry: { enabled: false, maxRetries: 0 } }));
await once(upstream.listen(0, '127.0.0.1'), 'listening');
const origin = 'http://127.0.0.1:31415';
const upstreamOrigin = `http://127.0.0.1:${upstream.address().port}`;
const server = spawn(binary, [
  'serve', '--addr', '127.0.0.1:31415', '--multi-tenant', '--fetch-usage=false', '--sr-switch-interval=0',
  '--reset-credit-interval=0', '--shutdown-timeout=3s',
  '--claude-upstream', upstreamOrigin, '--api-upstream', upstreamOrigin, '--sessions', `${root}/state/sessions.json`,
], {
  cwd: work,
  env: { PATH: '/usr/local/bin:/usr/bin:/bin', HOME: `${root}/sr-home`, TMPDIR: `${root}/scratch`, SUBROUTER_STATE_DIR: `${root}/state`, SUBROUTER_ADMIN_TOKEN: admin },
  stdio: ['ignore', 'pipe', 'pipe'],
});
let serverError;
server.on('error', error => { serverError = error; });
let serverLogs = '';
server.stdout.on('data', chunk => { serverLogs += chunk; });
server.stderr.on('data', chunk => { serverLogs += chunk; });

async function api(path, token, body) {
  const headers = { authorization: `Bearer ${token}` };
  if (body) headers['content-type'] = 'application/json';
  const response = await fetch(`${origin}${path}`, { method: body ? 'POST' : 'GET', headers, body: body ? JSON.stringify(body) : undefined, signal: AbortSignal.timeout(4000) });
  assert.equal(response.status, 200, `${path}: HTTP ${response.status}`);
  return await response.json();
}

function runPi(token, args, stopOnQuotaRetry = false) {
  return new Promise((resolve, reject) => {
    const tree = spawn(process.execPath, [cli, '--no-approve', '--no-skills', '--no-context-files', '--no-prompt-templates', ...args], {
      cwd: work, env: {
        PATH: '/usr/local/bin:/usr/bin:/bin', HOME: home, TMPDIR: `${root}/scratch`, LANG: 'C.UTF-8', TERM: 'dumb',
        XDG_RUNTIME_DIR: home,
        PI_CODING_AGENT_DIR: agent, PI_HARNESS_STORE: `${root}/fixture.db`, PI_SKIP_VERSION_CHECK: '1', PI_OFFLINE: '1',
        SUBROUTER_URL: origin, SUBROUTER_TOKEN: token,
      }, stdio: ['ignore', 'pipe', 'pipe'],
    });
    let stdout = '';
    let stderr = '';
    let stoppedOnQuotaRetry = false;
    let stopTimer;
    const kill = setTimeout(() => tree.kill('SIGKILL'), 60000);
    tree.stdout.on('data', chunk => { stdout += chunk; });
    tree.stderr.on('data', chunk => {
      stderr += chunk;
      if (stopOnQuotaRetry && !stoppedOnQuotaRetry && /Waiting on the gateway \(retry \d+, next in/.test(stderr)) {
        stoppedOnQuotaRetry = true;
        tree.kill('SIGTERM');
        // Pi waits for disposal on the first signal and exits on the second.
        stopTimer = setTimeout(() => tree.kill('SIGTERM'), 1500);
      }
    });
    tree.on('error', reject);
    tree.on('close', (code, signal) => {
      clearTimeout(kill);
      clearTimeout(stopTimer);
      resolve({ code, signal, stdout, stderr, stoppedOnQuotaRetry });
    });
  });
}

function events(result) {
  if (result.stderr) console.error(safe(result.stderr.trim()));
  return result.stdout.split('\n').filter(Boolean).map(line => JSON.parse(line));
}

function latestAnswer(run) {
  return run.findLast(event => event.type === 'message_end' && event.message.role === 'assistant')?.message;
}

try {
  let healthy = false;
  for (let attempt = 0; attempt < 50; attempt++) {
    if (serverError) throw serverError;
    try {
      await api('/_subrouter/health', admin);
      healthy = true;
      break;
    } catch {
      await sleep(100);
    }
  }
  assert(healthy, 'Subrouter health never became ready');
  const created = await api('/_subrouter/tenants', admin, { name: 'Pi fixture' });
  secrets.push(created.key);
  const accountUpload = setup
    ? { provider: 'claude', label: 'pi-fixture', claudeAiOauth: { accessToken: upstreamKey, expiresAt: Date.now() + 31536000000, scopes: ['user:inference'] } }
    : { provider: 'anthropic-apikey', label: 'pi-fixture', apiKey: upstreamKey };
  await api('/_subrouter/accounts', created.key, accountUpload);
  const tenant = await api(`/_subrouter/tenants/${created.tenant.id}/keys`, admin, {});
  secrets.push(tenant.key);
  if (setup) await api('/_subrouter/usage-status?refresh=1', tenant.key);
  const snapshot = await api('/_subrouter/usage-status?snapshot=1', tenant.key);
  assert(snapshot.some(account => account.provider === 'claude'), 'No Claude account in the tenant status snapshot');
  const discovery = await runPi(tenant.key, ['--list-models', model]);
  assert.equal(discovery.code, 0, safe(discovery.stderr));
  assert.match(discovery.stdout, new RegExp(`(?:^|\\n)subrouter\\s+${model}\\s`), safe(discovery.stderr || discovery.stdout));
  console.log('PASS Pi discovery registered the Claude model from real Subrouter');

  const account = snapshot.find(account => account.provider === 'claude');
  console.log(`Claude snapshot: auth_checked=${account.auth_checked} auth_valid=${account.auth_valid} enabled=${account.enabled} available=${account.available}`);
  const provider = setup ? 'subrouter' : 'subrouter-claude';
  const select = ['--mode', 'json', '--session-dir', `${root}/sessions`, '--model', `${provider}/${model}`, '--thinking', 'off'];
  const first = await runPi(tenant.key, [...select, 'pi-stream-marker']);
  const firstEvents = events(first);
  assert.equal(first.code, 0, safe(first.stderr));
  assert.equal(latestAnswer(firstEvents)?.content.find(block => block.type === 'text')?.text, 'pi stream ready', safe(latestAnswer(firstEvents)?.errorMessage));
  assert.deepEqual(firstEvents.filter(e => e.assistantMessageEvent?.type === 'text_delta').map(e => e.assistantMessageEvent.delta), ['pi stream ', 'ready']);
  assert(calls.some(call => call.name === 'stream' && call.model === model && call.stream === true));
  console.log('PASS Pi streamed two text deltas through Subrouter');

  const sessionFiles = (await readdir(`${root}/sessions`)).filter(path => path.endsWith('.jsonl'));
  assert.equal(sessionFiles.length, 1);
  const resume = await runPi(tenant.key, [...select, '--session', join(`${root}/sessions`, sessionFiles[0]), 'pi-resume-marker']);
  const resumeEvents = events(resume);
  assert.equal(resume.code, 0, safe(resume.stderr));
  assert.equal(resumeEvents[0].id, firstEvents[0].id);
  assert.equal(latestAnswer(resumeEvents)?.content.find(block => block.type === 'text')?.text, 'pi history resumed', safe(latestAnswer(resumeEvents)?.errorMessage));
  assert(calls.some(call => call.name === 'resume' && call.resumed));
  console.log('PASS Pi resumed the saved session and sent prior dialogue upstream');

  const tool = await runPi(tenant.key, [...select, '--no-session', 'pi-tool-marker']);
  const toolEvents = events(tool);
  assert.equal(tool.code, 0, safe(tool.stderr));
  const toolResults = toolEvents.filter(e => e.type === 'tool_execution_end');
  assert(toolResults.some(e => e.toolName === 'fabric_exec' && e.isError === false && hasContent(e.result, toolProof)), safe(JSON.stringify(toolResults)));
  assert.equal(latestAnswer(toolEvents)?.content.find(block => block.type === 'text')?.text, 'pi tool confirmed', safe(latestAnswer(toolEvents)?.errorMessage));
  assert(calls.some(call => call.name === 'tool' && call.fabric));
  assert(calls.some(call => call.name === 'tool-result'));
  console.log('PASS Pi ran Fabric and sent the result back through Subrouter');

  const quota = await runPi(tenant.key, [...select, '--no-session', 'pi-quota-marker'], true);
  const quotaEvents = events(quota);
  const message = latestAnswer(quotaEvents);
  assert.equal(message?.stopReason, 'error');
  assert.match(message.errorMessage, /503 no non-exhausted claude accounts available/, safe(message.errorMessage));
  assert(calls.some(call => call.name === 'quota' && call.model === model));
  assert(quota.stoppedOnQuotaRetry && (quota.code === 143 || quota.signal === 'SIGTERM'),
    `Pi did not stop on the scheduled quota retry (exit ${quota.code}, signal ${quota.signal})`);
  console.log('PASS Pi reported the exhausted Claude pool and scheduled a retry');
} catch (error) {
  console.error(safe(error.stack));
  console.error(`Fixture observed ${JSON.stringify(calls)}`);
  console.error(safe(serverLogs));
  process.exitCode = 1;
} finally {
  server.kill('SIGTERM');
  if (!serverError && server.exitCode === null && server.signalCode === null) await once(server, 'close');
  upstream.closeAllConnections();
  upstream.close();
  await rm(root, { recursive: true, force: true });
}
