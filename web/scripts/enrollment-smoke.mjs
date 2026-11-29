// Real-browser enrollment regression test, with local API fixtures and an isolated Chrome profile.
// Uses the project's Vite and Node's WebSocket client; no test dependency or browser download.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { existsSync } from "node:fs";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { randomBytes, randomUUID } from "node:crypto";
import { fileURLToPath } from "node:url";
import react from "@vitejs/plugin-react";
import { createServer } from "vite";

const chromePath = process.env.CHROME_BIN ?? [
  "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
  "/usr/bin/google-chrome", "/usr/bin/chromium", "/usr/bin/chromium-browser",
].find(existsSync);
if (!chromePath) throw new Error("Chrome is required; set CHROME_BIN to its executable.");

const password = randomBytes(24).toString("hex");
const localId = randomUUID(), remoteId = randomUUID(), otherRegionId = randomUUID();
const started = new Date().toISOString(), expires = new Date(Date.now() + 900_000).toISOString();
const machine = (id, name, region = "local", remote = false) => ({
  id, name, region, os: "linux", arch: "amd64", cpus: 8, memory_mib: 32768, accelerators: [],
  sharing: "private", status: "online", workloads: 0, last_seen_at: started, created_at: started,
  ...(remote ? { agent_certificate: { status: "active", expires_at: expires } } : {}),
});
const machines = [machine(localId, "solo"), machine(remoteId, "remote-worker", "local", true), machine(otherRegionId, "other-region", "elsewhere", true)];
const enrollments = [];
const attempts = [];
let enabled = true, authMode = "local", latest, blocked = false, release;
let tokenRevocations = 0, machineRevocations = 0, aborted = 0;

async function fixture(req, res, next) {
  if (!req.url.startsWith("/v1/")) return next();
  const send = (status, body) => { res.writeHead(status, { "Content-Type": "application/json", "Cache-Control": "no-store" }); res.end(JSON.stringify(body)); };
  const fail = () => send(403, { error: { code: "forbidden", message: "Your current password is wrong", request_id: "enrollment-browser-request" } });
  try {
    if (req.method === "GET" && req.url === "/v1/auth/me") return send(200, { subject: "owner", tenant: "home", role: "owner", auth_mode: authMode });
    if (req.method === "GET" && req.url === "/v1/teams") return send(200, { items: [{ slug: "home", name: "home", tier: "trusted", created_at: "2026-11-01T00:00:00Z" }] });
    if (req.method === "GET" && req.url === "/v1/machines") return send(200, { items: machines });
    if (req.method === "GET" && req.url === "/v1/agent-enrollments") return send(200, { items: enrollments, enabled, ...(enabled ? { region: "local" } : {}) });
    assert.equal(req.headers["x-einsora-csrf"], "1", "mutation omitted CSRF header");
    if (req.method === "POST" && req.url === "/v1/agent-enrollments") {
      let raw = ""; for await (const part of req) raw += part;
      const input = JSON.parse(raw); attempts.push(input);
      if (blocked) {
        res.once("close", () => { if (!res.writableEnded) aborted++; });
        await new Promise((done) => { release = done; });
      }
      if (res.destroyed) return;
      if (input.password !== password) return fail();
      const target = machines.find((m) => m.id === input.machine_id);
      const record = { id: randomUUID(), machine_id: target?.id ?? randomUUID(), name: target?.name ?? input.name, region: "local", created_at: started, expires_at: expires };
      enrollments.push(record);
      latest = { ...record, token: `eet_${randomBytes(32).toString("base64url")}`, server_url: "https://lab.example:8443", ca_sha256: "a".repeat(64) };
      return send(201, latest);
    }
    if (req.method === "DELETE" && req.url.startsWith("/v1/agent-enrollments/")) {
      tokenRevocations++;
      const e = enrollments.find((e) => e.id === decodeURIComponent(req.url.split("/").pop()));
      assert.ok(e, "UI revoked an unknown enrollment"); e.revoked_at = new Date().toISOString();
      return send(200, { status: "revoked" });
    }
    if (req.method === "POST" && req.url.endsWith("/revoke-agent")) {
      machineRevocations++;
      const m = machines.find((m) => m.id === req.url.split("/")[3]);
      assert.ok(m?.agent_certificate, "UI revoked a Solo agent"); m.status = "offline";
      m.agent_certificate.status = "revoked"; m.agent_certificate.revoked_at = new Date().toISOString();
      return send(200, { status: "revoked" });
    }
    send(404, { error: { code: "not_found", message: "Not found" } });
  } catch { send(500, { error: { code: "fixture_error", message: "Browser fixture failed" } }); }
}

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const profile = await mkdtemp(join(tmpdir(), "einsora-enrollment-browser-"));
let chrome, socket, vite;
const pending = new Map();
const loadWaiters = [];
let sequence = 0;
const pause = (ms) => new Promise((done) => setTimeout(done, ms));
async function until(predicate, message) {
  const deadline = Date.now() + 15_000;
  while (Date.now() < deadline) { if (await predicate()) return; await pause(50); }
  throw new Error(message);
}
function cdp(method, params = {}) {
  const id = ++sequence;
  return new Promise((resolve, reject) => {
    pending.set(id, { resolve, reject }); socket.send(JSON.stringify({ id, method, params }));
  });
}
async function evaluate(expression) {
  const result = await cdp("Runtime.evaluate", { expression, awaitPromise: true, returnByValue: true, userGesture: true });
  if (result.exceptionDetails) throw new Error("Browser expression failed");
  return result.result.value;
}
const textIncludes = (text) => evaluate(`document.body.innerText.includes(${JSON.stringify(text)})`);
function pageLoad() {
  return new Promise((done, reject) => {
    const timer = setTimeout(() => reject(new Error("Browser page did not load")), 15_000);
    loadWaiters.push(() => { clearTimeout(timer); done(); });
  });
}
async function reload() { const loaded = pageLoad(); await cdp("Page.reload"); await loaded; }
async function navigate(path) {
  const loaded = pageLoad();
  await cdp("Page.navigate", { url: `${vite.resolvedUrls.local[0].replace(/\/$/, "")}${path}` });
  await loaded;
}
async function click(text) {
  assert.ok(await evaluate(`(() => { const e=[...document.querySelectorAll('button,a')].find(e=>e.textContent.trim()===${JSON.stringify(text)}); if(!e)return false;e.click();return true; })()`), `Missing action: ${text}`);
}
async function submit(name, value = password) {
  await evaluate(`(() => { const f=document.querySelector('form');if(f.elements.name)f.elements.name.value=${JSON.stringify(name)};if(f.elements.password)f.elements.password.value=${JSON.stringify(value)};f.requestSubmit(); })()`);
}

try {
  vite = await createServer({ root, configFile: false, plugins: [react(), { name: "enrollment-fixture", configureServer: (server) => { server.middlewares.use(fixture); } }], server: { host: "127.0.0.1", port: 0 }, logLevel: "error" });
  await vite.listen();
  chrome = spawn(chromePath, ["--headless=new", "--no-first-run", "--no-default-browser-check", "--disable-sync", "--disable-extensions", "--disable-background-networking", "--remote-debugging-address=127.0.0.1", "--remote-debugging-port=0", `--user-data-dir=${profile}`, "about:blank"], { stdio: "ignore" });
  const portFile = join(profile, "DevToolsActivePort");
  await until(() => existsSync(portFile), "Chrome did not expose its temporary debugger");
  const port = (await readFile(portFile, "utf8")).split("\n")[0];
  const pages = await (await fetch(`http://127.0.0.1:${port}/json/list`)).json();
  socket = new WebSocket(pages.find((p) => p.type === "page").webSocketDebuggerUrl);
  await new Promise((done, reject) => { socket.addEventListener("open", done, { once: true }); socket.addEventListener("error", reject, { once: true }); });
  socket.addEventListener("message", ({ data }) => {
    const result = JSON.parse(data); if (result.method === "Page.loadEventFired") { for (const done of loadWaiters.splice(0)) done(); } const call = pending.get(result.id); if (!call) return;
    pending.delete(result.id); if (result.error) call.reject(new Error("Browser protocol command failed")); else call.resolve(result.result);
  });
  await cdp("Page.enable"); await navigate("/machines");
  await until(() => textIncludes("Local agent"), "Machines page did not load");
  assert.equal(await evaluate(`document.getElementById('machine-${localId}').querySelector('.actions').children.length`), 0, "Solo machine has remote credential controls");
  await click("Agent enrollment");
  await until(() => textIncludes("Create enrollment token"), "Enrollment form did not load");

  // Inspect the actual application's MutationCache while its credential request is blocked.
  await evaluate(`(async () => {
    const url=performance.getEntriesByType('resource').find(e=>e.name.includes('/@tanstack_react-query')).name;
    const core=await import(url);const original=core.MutationCache.prototype.build;
    core.MutationCache.prototype.build=function(...args){window.__enrollmentCache=this;return original.apply(this,args)};
    window.__enrollmentOnline=core.onlineManager;core.onlineManager.setOnline(false);
  })()`);
  blocked = true; await submit("browser-worker");
  await until(() => attempts.length === 1, "Credential request paused while offline instead of starting");
  assert.equal(await evaluate(`JSON.stringify(window.__enrollmentCache.getAll().map(m=>m.state)).includes(${JSON.stringify(password)})`), false, "Password entered the pending mutation cache");
  assert.equal(await evaluate("document.querySelector('input[name=password]').value"), "", "Password remained in the form");
  release(); blocked = false;
  await until(() => evaluate("Boolean(document.querySelector('[data-testid=enrollment-token]'))"), "One-time token was not shown");
  await evaluate("window.__enrollmentOnline.setOnline(true)");
  await until(() => evaluate("window.__enrollmentCache.getAll().length===0"), "Credential mutation was retained after settlement");
  const first = latest;
  assert.equal(await evaluate(`document.querySelector('pre').textContent.includes(${JSON.stringify(first.token)})`), false, "Token entered command arguments");
  assert.equal(await evaluate(`(location.href+JSON.stringify(localStorage)+JSON.stringify(sessionStorage)).includes(${JSON.stringify(first.token)})`), false, "Token entered URL or browser storage");
  await click("Done"); assert.equal(await textIncludes(first.token), false, "Done did not clear the token");
  await reload(); await until(() => textIncludes("Create enrollment token"), "Reload did not restore the enrollment form");
  assert.equal(await textIncludes(first.token), false, "Token reappeared after reload");

  await submit("wrong-password", "incorrect");
  await until(() => textIncludes("Your current password is wrong (request ID enrollment-browser-request)"), "API error or request ID was hidden");
  await navigate(`/machines/enroll?machine=${remoteId}`);
  await until(() => textIncludes("Create renewal token"), "Renewal form did not load");
  await submit("");
  await until(() => evaluate("Boolean(document.querySelector('[data-testid=enrollment-token]'))"), "Renewal token not shown");
  assert.equal(attempts.at(-1).machine_id, remoteId, "Renewal targeted another machine");
  assert.equal(await evaluate(`document.querySelector('pre').textContent.includes("-machine-id '${remoteId}' -reenroll")`), true, "Renewal command lost its expected machine identity");
  const renewal = latest;
  await until(() => evaluate(`Boolean(document.getElementById('enrollment-${renewal.id}'))`), "Enrollment history did not refresh");
  await evaluate(`document.getElementById('enrollment-${renewal.id}').querySelector('button').click()`);
  assert.equal(tokenRevocations, 0, "Token revoked without confirmation");
  await click("Confirm token revocation"); await until(() => tokenRevocations === 1, "Confirmed token was not revoked");
  await until(async () => !(await textIncludes(renewal.token)), "Revocation did not hide the displayed secret");

  await navigate(`/machines/enroll?machine=${otherRegionId}`);
  await until(() => textIncludes("Use that region's dashboard"), "Renewal silently changed regions");
  assert.equal(await evaluate("Boolean(document.querySelector('button[type=submit]'))"), false);
  await navigate("/machines"); await until(() => textIncludes("Revoke remote-worker"), "Remote machine controls missing");
  await click("Revoke remote-worker"); assert.equal(machineRevocations, 0, "Agent revoked without confirmation");
  await click("Confirm agent revocation"); await until(() => machineRevocations === 1, "Confirmed machine not revoked");
  await until(() => evaluate(`document.getElementById('machine-${remoteId}').innerText.includes('revoked')`), "Machine certificate status did not refresh");

  enabled = false; await navigate("/machines/enroll");
  await until(() => textIncludes("Network enrollment is disabled"), "Disabled listener state missing");
  assert.equal(await evaluate("Boolean(document.querySelector('form'))"), false, "Disabled enrollment still offered a form");
  enabled = true; authMode = "oidc"; await cdp("Page.reload");
  await until(() => textIncludes("needs a local account session and password"), "Unsupported authentication was not explained");
  assert.equal(await evaluate("Boolean(document.querySelector('form'))"), false, "OIDC bearer auth offered token minting");

  authMode = "local"; await cdp("Page.reload");
  await until(() => textIncludes("Create enrollment token"), "Local enrollment form did not return");
  blocked = true; const count = attempts.length; await submit("leave-before-response");
  await until(() => attempts.length > count, "Pending navigation test never sent a request");
  await click("← Machines"); await until(() => aborted > 0, "Leaving the page did not abort its credential request");
  release(); blocked = false;
  if (process.env.EINSORA_BROWSER_SCREENSHOT) {
    await until(() => textIncludes("Agent enrollment"), "Machines page did not return after cancellation");
    const screenshot = await cdp("Page.captureScreenshot", { format: "png", captureBeyondViewport: true });
    await writeFile(process.env.EINSORA_BROWSER_SCREENSHOT, Buffer.from(screenshot.data, "base64"));
  }
  console.log("Enrollment browser checks passed: secret/cache handling, offline submission, renewal identity, errors, confirmations, region controls, disabled/auth states, and cancellation.");
} finally {
  release?.(); socket?.close();
  if (chrome && chrome.exitCode === null && chrome.signalCode === null) { const stopped = new Promise((done) => chrome.once("exit", done)); chrome.kill(); await stopped; }
  await vite?.close(); await rm(profile, { recursive: true, force: true });
}
