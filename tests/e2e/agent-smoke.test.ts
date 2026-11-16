import {env} from 'node:process';
import {mkdir, rm, stat} from 'node:fs/promises';
import {createServer} from 'node:http';
import type {AddressInfo} from 'node:net';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {test, expect} from '@playwright/test';
import type {APIRequestContext, BrowserContext, Page} from '@playwright/test';
import {apiAddCollaborator, apiCreateFiles, apiCreateRepo, apiHeaders, baseUrl, login, randomString} from './utils.ts';

const user = env.GITEA_TEST_E2E_USER;
// the account the e2e instance names as its agent (see tools/test-e2e.sh): every tool of a run
// works as this account, so a repository the spec drives has to let it in
const agent = 'e2e-agent';
const agentPassword = 'e2e-agent-password';
let agentReady = false;
const modelId = 'e2e-model';

let repo = '';
let repoId = 0;
let session = 0;

/** The agent account and its seat on a repository: without both, a run of this spec has no
 * rights to work with and fails before it can do anything. */
async function ensureAgent(request: APIRequestContext, name: string) {
  if (!agentReady) {
    const created = await request.post(`${baseUrl()}/api/v1/admin/users`, {
      headers: apiHeaders(),
      data: {username: agent, password: agentPassword, email: `${agent}@${env.GITEA_TEST_E2E_DOMAIN}`, must_change_password: false},
    });
    // both browser projects share one instance, so either may have created it already
    const complaint = created.ok() ? '' : await created.text();
    expect(created.ok() || complaint.includes('already exists'), complaint).toBe(true);
    agentReady = true;
  }
  await apiAddCollaborator(request, user, name, agent, {headers: apiHeaders()});
}

/** A stored credential of its own, so a provider the spec points somewhere is really called. */
async function storeKey(request: APIRequestContext): Promise<string> {
  const name = `smoke-key-${randomString(6)}`;
  const stored = await request.post('/-/admin/agent/keys/new', {form: {name, value: 'e2e-value'}, maxRedirects: 0});
  expect(stored.status(), await stored.text()).toBe(303);
  const page = await (await request.get(`/-/admin/agent/keys?q=${name}`)).text();
  const keyId = /\/-\/admin\/agent\/keys\/(\d+)/.exec(page)?.[1];
  expect(keyId, 'the stored key is not on the keys page').toBeTruthy();
  return keyId!;
}

/** A provider the spec scripts, addressed by the reference a role is assigned with. */
async function storeProvider(request: APIRequestContext, url: string): Promise<string> {
  const name = `smoke-${randomString(6)}`;
  const created = await request.post('/-/admin/agent/providers/new', {
    form: {name, provider: 'openai', base_url: url, api_key_id: await storeKey(request), manual_models: modelId, headers: ''},
    maxRedirects: 0,
  });
  expect(created.status(), await created.text()).toBe(303);
  // the list is paged, so the new provider is found by its own name rather than by position
  const providers = await (await request.get(`/-/admin/agent/providers?q=${name}`)).text();
  const providerId = /\/-\/admin\/agent\/providers\/(\d+)\/edit/.exec(providers)?.[1];
  expect(providerId, 'the new provider is not on the providers page').toBeTruthy();
  return `provider:${providerId}/${modelId}`;
}

async function repoIdOf(request: APIRequestContext, name: string): Promise<number> {
  const response = await request.get(`${baseUrl()}/api/v1/repos/${user}/${name}`, {headers: apiHeaders()});
  expect(response.ok(), `could not read ${name}: ${response.status()}`).toBe(true);
  return (await response.json()).id as number;
}

/** A session of the given repository, opened the way the new-conversation control opens one. */
async function sessionOf(request: APIRequestContext, id: number): Promise<number> {
  const response = await request.post('/-/agent/new', {form: {kind: 'repository', repo_id: String(id)}, maxRedirects: 0});
  return Number((response.headers()['location'] ?? '').split('/').pop());
}

/** The permissions the tools page shows, as the form would post them back. */
async function readPermissions(page: Page) {
  return await page.evaluate(() => {
    const modes: Record<string, string> = {};
    const enabled: Record<string, boolean> = {};
    for (const select of document.querySelectorAll<HTMLSelectElement>('select[name^="mode_"]')) {
      modes[select.name.slice('mode_'.length)] = select.value;
    }
    for (const box of document.querySelectorAll<HTMLInputElement>('input[name^="enabled_"]')) {
      enabled[box.name.slice('enabled_'.length)] = box.checked;
    }
    return {modes, enabled};
  });
}

type StubReply = {content?: string; reasoning?: string; calls?: Array<{name: string; args: string}>};
type ModelStub = {url: string; asked: Array<any>; close: () => Promise<void>; thought: () => void; piece: (text: string) => void; answer: () => void};

/** A model gateway this spec scripts. The instance talks to whatever endpoint its provider
 * points at, so a stub is how a run can be made to call a tool or to answer on demand. */
async function startModelStub(answer: (body: any, index: number) => StubReply, {hold = false} = {}): Promise<ModelStub> {
  const asked: Array<any> = [];
  // a held stream the test lets out one frame at a time, so it can look at the page between them
  let sayThought: (() => void) | undefined;
  let sayPiece: ((text: string) => void) | undefined;
  let sayAnswer: (() => void) | undefined;
  const server = createServer((req, res) => {
    const chunks: Array<Buffer> = [];
    req.on('data', (chunk: Buffer) => {
      chunks.push(chunk);
    });
    req.on('end', () => {
      const body = JSON.parse(Buffer.concat(chunks).toString() || '{}');
      asked.push(body);
      const reply = answer(body, asked.length - 1);
      // the wire shape names the tool's arguments, not the script's shorthand
      const calls = (reply.calls ?? []).map((call, index) => ({index, id: `call_${index}`, type: 'function', function: {name: call.name, arguments: call.args}}));
      const message = calls.length ?
        {role: 'assistant', tool_calls: calls, finish_reason: 'tool_calls'} :
        {role: 'assistant', content: reply.content ?? '', finish_reason: 'stop'};
      if (body.stream) {
        const frame = (delta: Record<string, unknown>) => `data: ${JSON.stringify({model: body.model, choices: [{index: 0, delta, finish_reason: null}]})}\n\n`;
        const thought = calls.length ? {} : {reasoning: reply.reasoning};
        const said = calls.length ? {tool_calls: calls} : {content: message.content};
        res.writeHead(200, {'Content-Type': 'text/event-stream'});
        if (hold) {
          // the stream is held open: the test says when the thought goes out, when each piece of
          // the answer does, and when the answer ends, so what the page does with each is seen
          let sentThought = false;
          let sentPiece = false;
          sayThought = () => {
            sentThought = true;
            res.write(frame({reasoning: reply.reasoning}));
          };
          sayPiece = (text: string) => {
            sentPiece = true;
            res.write(frame({content: text}));
          };
          sayAnswer = () => {
            const opening = sentThought ? {} : thought;
            const closing = sentPiece ? {content: ''} : said;
            res.end(`${frame({...opening, ...closing})}data: [DONE]\n\n`);
          };
          return;
        }
        res.end(`${frame({...thought, ...said})}data: [DONE]\n\n`);
        return;
      }
      res.writeHead(200, {'Content-Type': 'application/json'});
      res.end(JSON.stringify({id: 'stub', model: body.model, choices: [{index: 0, message, finish_reason: message.finish_reason}]}));
    });
  });
  const listening = Promise.withResolvers<void>();
  server.listen(0, '127.0.0.1', () => listening.resolve());
  await listening.promise;
  const closed = () => {
    const done = Promise.withResolvers<void>();
    server.close(() => done.resolve());
    return done.promise;
  };
  const url = `http://127.0.0.1:${(server.address() as AddressInfo).port}/v1`;
  return {url, asked, close: closed, thought: () => sayThought?.(), piece: (text) => sayPiece?.(text), answer: () => sayAnswer?.()};
}

/** The whole permissions form, so one tool can be changed without emptying the others. */
async function postPermissions(page: Page, change: (form: Record<string, string>) => void) {
  await page.goto('/-/admin/agent/tools');
  const before = await readPermissions(page);
  const form: Record<string, string> = {};
  for (const [name, mode] of Object.entries(before.modes)) form[`mode_${name}`] = mode;
  for (const [name, on] of Object.entries(before.enabled)) {
    if (on) form[`enabled_${name}`] = 'true';
  }
  change(form);
  const posted = await page.request.post('/-/admin/agent/tools', {form, maxRedirects: 0});
  expect([302, 303], await posted.text()).toContain(posted.status());
}

async function enableTool(page: Page, name: string, mode: string) {
  await postPermissions(page, (form) => {
    form[`mode_${name}`] = mode;
    form[`enabled_${name}`] = 'true';
  });
}

/** The tools, the roles and the providers are instance-wide state, and every browser project
 * runs against the same instance. A run has to reach the model stub this file registered, and
 * the project that gets there second would otherwise find the roles pointing at a stub the first
 * one has already closed — so the lock is held for the whole file, not for one write of it. */
async function holdInstanceLock(): Promise<() => Promise<void>> {
  const lock = join(tmpdir(), 'gitea-e2e-agent-tools.lock');
  const deadline = Date.now() + 90_000;
  for (;;) {
    try {
      await mkdir(lock);
      break;
    } catch {
      let heldMs: number | undefined;
      try {
        heldMs = (await stat(lock)).mtimeMs; // the holder may have left between the mkdir and the stat
      } catch {
        heldMs = undefined;
      }
      if (heldMs && Date.now() - heldMs > 60_000) {
        await rm(lock, {recursive: true, force: true}); // a run that died holding it
      } else if (Date.now() > deadline) {
        throw new Error('the tools lock was never released');
      }
      // two browser processes share no clock: a contended lock can only be waited out
      const {promise, resolve} = Promise.withResolvers<void>();
      setTimeout(resolve, 100);
      await promise;
    }
  }
  return () => rm(lock, {recursive: true, force: true});
}

/** What the model of the session is scripted to do: a tool call when the last thing asked for one,
 * and an answer once a tool has run. */
function scriptA(body: any): StubReply {
  const messages: Array<any> = body.messages ?? [];
  // a tool result in the run's own messages means a call already ran, which is the turn's end
  if (messages.some((message) => message.role === 'tool')) return {content: 'done'};
  if (!body.tools?.length) return {content: 'done'};
  const asked: string = messages.findLast((message) => message.role === 'user')?.content ?? '';
  if (asked.includes('branch')) {
    return {calls: [{name: 'gitea_create_branch', args: JSON.stringify({branch: 'smoke-branch', from: 'main', repository: `${user}/${repo}`})}]};
  }
  if (asked.includes('ask')) {
    return {calls: [{name: 'gitea_ask_user', args: JSON.stringify({question: 'Which window should be kept?', options: '30 | 60', why: 'the fixture asks'})}]};
  }
  if (asked.includes('read')) return {calls: [{name: 'gitea_list_files', args: '{}'}]};
  return {content: 'done'};
}

/** What the decision model is scripted to answer, told apart by the prompt it was asked with. */
function scriptB(body: any): StubReply {
  const system: string = body.messages?.[0]?.content ?? '';
  if (system.includes('nobody is available now')) return {content: JSON.stringify({allow: true, reason: 'the smoke asks for exactly this'})};
  if (system.includes('nobody will answer the question below')) return {content: 'keep 30'};
  return {content: 'not a decision'};
}

/** The state of the newest run of a session, as the API reports it. */
async function runStatusOf(request: APIRequestContext, id: number): Promise<string> {
  const response = await request.get(`${baseUrl()}/api/v1/agent/sessions/${id}`, {headers: apiHeaders()});
  expect(response.ok(), await response.text()).toBe(true);
  return (await response.json()).run.status;
}

/** Wait for the run a message started to end, and hold it to having succeeded: a smoke follows
 * outcomes, so a run that failed is a failure of the smoke and says why through the run's error. */
async function awaitRun(request: APIRequestContext, id: number) {
  await expect.poll(() => runStatusOf(request, id), {timeout: 15_000, message: 'the run never ended'}).toMatch(/^(succeeded|failed|canceled)$/);
  const response = await request.get(`${baseUrl()}/api/v1/agent/sessions/${id}`, {headers: apiHeaders()});
  const run = (await response.json()).run;
  expect(run.status, run.error).toBe('succeeded');
}

/** Send a message the way the composer does and wait for the run it started. */
async function ask(request: APIRequestContext, id: number, content: string) {
  const posted = await request.post(`/-/agent/${id}/messages`, {form: {content}, maxRedirects: 0});
  expect([200, 204, 303], await posted.text()).toContain(posted.status());
  await awaitRun(request, id);
}

// one entry per admin page, with a control only that page renders: a smoke reads a selector
// rather than a sentence, so the instance's language does not matter
const pages: Array<[string, string]> = [
  ['/-/admin/agent/providers', 'a[href$="/providers/new"]'],
  ['/-/admin/agent/keys', 'a[href$="/keys/new"]'],
  ['/-/admin/agent/groups', 'a[href$="/groups/new"]'],
  ['/-/admin/agent/runs', '.agent-runs-stats'],
  ['/-/admin/agent/mcp', 'a[href$="/mcp/new"]'],
];
// a page whose control is drawn by the browser and kept out of sight: the select Fomantic
// replaces, and the modal it shows on demand
const hidden: Array<[string, string]> = [
  ['/-/admin/agent/roles', 'select[name="role_decision"]'],
  ['/-/admin/agent/tools', 'select[name^="mode_"]'],
  ['/-/admin/agent/skills', '#agent-skill-modal'],
];

test.describe.serial('agent smoke', () => {
  // the fixture may fail part way through, and teardown still has to close what it started
  const stubs: Array<ModelStub> = [];
  let context: BrowserContext | undefined;
  let release: (() => Promise<void>) | undefined;

  test.beforeAll(async ({browser}) => {
    release = await holdInstanceLock();
    const fixture = await browser.newContext({baseURL: baseUrl()});
    context = fixture;
    const page = await fixture.newPage();
    await login(page);

    repo = `e2e-smoke-${randomString(6)}`;
    await apiCreateRepo(page.request, {name: repo});
    await ensureAgent(page.request, repo);
    await apiCreateFiles(page.request, user, repo, [{path: 'smoke.md', content: 'the smoke fixture\n'}]);
    repoId = await repoIdOf(page.request, repo);
    session = await sessionOf(page.request, repoId);

    const answers = await startModelStub(scriptA);
    const decides = await startModelStub(scriptB);
    stubs.push(answers, decides);
    const refA = await storeProvider(page.request, answers.url);
    const refB = await storeProvider(page.request, decides.url);
    // the session answers with one model and decides with the other, so what a run does is
    // told apart from who decided it
    await page.request.post('/-/admin/agent/roles', {form: {role_repository: refA, role_decision: refB}, maxRedirects: 0});
    const roles = await (await page.request.get('/-/admin/agent/roles')).text();
    expect(roles, 'the repository role was not kept').toContain(`value="${refA}" selected`);
    expect(roles, 'the decision role was not kept').toContain(`value="${refB}" selected`);
    await enableTool(page, 'gitea_create_branch', 'manual');
  });

  test.afterAll(async () => {
    for (const stub of stubs) await stub.close();
    await context?.close();
    // the stubs go first: another project takes the lock to point the roles at its own
    await release?.();
  });

  test('the instance serves and the agent page initialises', async ({page}) => {
    await login(page);
    expect((await page.goto('/'))?.status()).toBe(200);
    expect((await page.goto('/-/agent'))?.status()).toBe(200);

    // a rebuilt frontend and a running server have to agree on the asset name
    const bundle = page.locator('script[src*="assets/js/index"]').first();
    await expect(bundle, 'the page imports no frontend bundle').toHaveAttribute('src', /assets\/js\/index/);
    expect((await page.request.get((await bundle.getAttribute('src'))!)).status()).toBe(200);

    expect((await page.goto(`/-/agent/${session}`))?.status()).toBe(200);
    await expect(page.locator('.agent-chat-input')).toBeVisible();
    await expect(page.locator('.agent-chat-composer')).toBeVisible();
  });

  test('a run calls a read tool, and the transcript has what it read and the answer', async ({page}) => {
    await login(page);
    await ask(page.request, session, 'read the files');
    await page.goto(`/-/agent/${session}`);
    await expect(page.locator('.agent-chat-message.tool', {hasText: 'gitea_list_files'})).toBeVisible();
    await expect(page.locator('.agent-chat-tool', {hasText: 'smoke.md'})).toBeVisible();
    await expect(page.locator('.agent-chat-message.assistant', {hasText: 'done'})).toBeVisible();
  });

  test('a manual call under autopilot is decided by the model, and no reader is asked', async ({page}) => {
    await login(page);
    const toggled = await page.request.post(`/-/agent/${session}/autopilot`, {form: {autopilot: 'on', back: `/-/agent/${session}`}, maxRedirects: 0});
    expect(toggled.status(), await toggled.text()).toBe(303);
    // the control says the session, not only the instance, was switched
    await page.goto(`/-/agent/${session}`);
    const button = page.locator('form.agent-chat-autopilot button[name="autopilot"]');
    await expect(button).toHaveAttribute('value', 'off');
    await expect(button).toContainText('Autopilot on');

    await ask(page.request, session, 'make the branch');
    await expect.poll(async () => (await page.request.get(`${baseUrl()}/api/v1/repos/${user}/${repo}/branches/smoke-branch`, {headers: apiHeaders()})).status(),
      {message: 'the branch the run was asked for is not there'}).toBe(200);
    await page.goto(`/-/agent/${session}`);
    await expect(page.locator('.agent-chat-tool', {hasText: /(autopilot allowed this call|the run reviewed this call and allowed it)/})).toBeVisible();
    await expect(page.locator('.agent-chat-approval')).toHaveCount(0);
    expect((await (await page.request.get(`/api/v1/agent/sessions/${session}/approvals`, {headers: apiHeaders()})).json()).total).toBe(0);
  });

  test('the decision model answers a question instead of a reader', async ({page}) => {
    await login(page);
    await ask(page.request, session, 'ask me something');
    await page.goto(`/-/agent/${session}`);
    await expect(page.locator('.agent-chat-tool', {hasText: 'Autopilot answered this instead of asking: keep 30'})).toBeVisible();
    await expect(page.locator('.agent-chat-approval')).toHaveCount(0);
  });

  test('a call that runs by itself is not put to anyone', async ({page}) => {
    await login(page);
    await ask(page.request, session, 'read the files again');
    await page.goto(`/-/agent/${session}`);
    const record = page.locator('.agent-chat-tool', {hasText: 'gitea_list_files'}).first();
    await expect(record).toBeVisible();
    expect(await record.textContent()).not.toMatch(/allowed this call|reviewed this call/);
  });

  test('the admin pages render', async ({page}) => {
    await login(page);
    for (const [path, marker] of pages) {
      expect((await page.goto(path))?.status(), `${path} did not render`).toBe(200);
      await expect(page.locator(marker), `${marker} is missing from ${path}`).toBeVisible();
    }
    for (const [path, marker] of hidden) {
      expect((await page.goto(path))?.status(), `${path} did not render`).toBe(200);
      await expect(page.locator(marker).first(), `${marker} is missing from ${path}`).toBeAttached();
    }
  });

  test('a session round trips through the chat API', async ({request}) => {
    const created = await request.post(`${baseUrl()}/api/v1/agent/sessions`, {
      headers: apiHeaders(),
      data: {kind: 'repository', repo_id: repoId, content: 'read the files'},
    });
    expect(created.status(), await created.text()).toBe(201);
    const opened = await created.json();
    expect(opened.run.status, 'the session was opened without a run').toBeTruthy();

    await awaitRun(request, opened.id);
    const messages = await (await request.get(`${baseUrl()}/api/v1/agent/sessions/${opened.id}/messages`, {headers: apiHeaders()})).json();
    expect(messages.list.some((message: any) => message.role === 'tool' && message.content.includes('smoke.md')), 'the transcript holds no tool result').toBe(true);

    expect((await request.delete(`${baseUrl()}/api/v1/agent/sessions/${opened.id}`, {headers: apiHeaders()})).status()).toBe(204);
    expect((await request.get(`${baseUrl()}/api/v1/agent/sessions/${opened.id}`, {headers: apiHeaders()})).status()).toBe(404);
  });
});
