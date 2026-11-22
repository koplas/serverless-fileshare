import { openHistory, saveRecord, loadRecord, removeRecord, StorageError, type TransferRecord, type Receipt } from "./db";

const MAX_SIZE = 107374182400;
const PART_SIZE = 33554432;
const EMPTY_SHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";
const MAX_WORKERS = 4;

type Phase = "ready" | "connecting" | "verifying" | "uploading" | "completing" | "paused" | "complete" | "error" | "cancelling";
interface Session {
  id: string;
  name: string;
  size: number;
  lastModified: number;
  partSize: number;
  createdAt: string;
  expiresAt: string;
  completed: boolean;
  url?: string;
  parts?: Receipt[];
}
interface SignedPart { number: number; url: string; headers: Record<string, string> }
interface Runtime {
  record: TransferRecord;
  file?: File;
  phase: Phase;
  message: string;
  controller?: AbortController;
  operation?: Promise<void>;
  loaded: Map<number, number>;
  verified: number;
  verificationTotal: number;
  view: TransferView;
}
interface TransferView {
  element: HTMLElement;
  name: HTMLElement;
  meta: HTMLElement;
  status: HTMLElement;
  progress: HTMLProgressElement;
  detail: HTMLElement;
  message: HTMLElement;
  resume: HTMLButtonElement;
  pause: HTMLButtonElement;
  cancel: HTMLButtonElement;
  reselect: HTMLLabelElement;
  picker: HTMLInputElement;
  linkRow: HTMLElement;
  link: HTMLInputElement;
  download: HTMLAnchorElement;
  forget: HTMLButtonElement;
}

function byId<T extends HTMLElement>(id: string): T {
  const element = document.getElementById(id);
  if (!element) throw new Error(`Missing page element: ${id}`);
  return element as T;
}
const passwordInput = byId<HTMLInputElement>("password");
const accessForm = byId<HTMLFormElement>("access-form");
const accessState = byId("access-state");
const unlock = byId<HTMLButtonElement>("unlock");
const filePicker = byId<HTMLInputElement>("file-picker");
const uploadButton = byId<HTMLButtonElement>("upload");
const selection = byId("selection");
const dropZone = byId("drop-zone");
const notice = byId("notice");
const transfers = byId("transfers");
const runtimes = new Map<string, Runtime>();
let password = "";
let selectedFiles: File[] = [];
let supported = false;
let storageHealthy = true;
let active: Runtime | undefined;
let adding = false;
let renderQueued = false;

function showNotice(message: string): void {
  notice.textContent = message;
  notice.hidden = !message;
}
function errorText(error: unknown): string {
  return error instanceof Error ? error.message : "Something went wrong. Please try again.";
}
function abortError(): DOMException { return new DOMException("Transfer paused", "AbortError"); }
function checkAbort(signal: AbortSignal): void { if (signal.aborted) throw abortError(); }
function formatBytes(bytes: number): string {
  if (bytes === 0) return "0 B";
  const units = ["B", "KiB", "MiB", "GiB"];
  const index = Math.min(Math.floor(Math.log(bytes) / Math.log(1024)), units.length - 1);
  return `${(bytes / 1024 ** index).toLocaleString(undefined, { maximumFractionDigits: index ? 1 : 0 })} ${units[index]}`;
}
function make<K extends keyof HTMLElementTagNameMap>(tag: K, className = "", text = ""): HTMLElementTagNameMap[K] {
  const element = document.createElement(tag);
  element.className = className;
  element.textContent = text;
  return element;
}
function button(label: string, className: string, action: () => void): HTMLButtonElement {
  const element = make("button", className, label);
  element.type = "button";
  element.addEventListener("click", action);
  return element;
}
function scheduleRender(): void {
  if (renderQueued) return;
  renderQueued = true;
  requestAnimationFrame(() => {
    renderQueued = false;
    renderAll();
  });
}
function renderAll(): void {
  uploadButton.disabled = !supported || !storageHealthy || !password || !selectedFiles.length || !!active || adding;
  filePicker.disabled = !supported || !storageHealthy;
  unlock.textContent = password ? "Replace password" : "Use password";
  accessState.textContent = password ? "Password held in memory. It will be checked when you start or resume a transfer." : "Enter the shared password to start or manage an upload.";
  const count = runtimes.size;
  byId("history-count").textContent = `${count} ${count === 1 ? "file" : "files"}`;
  byId("empty").hidden = count !== 0;
  for (const runtime of runtimes.values()) renderTransfer(runtime);
}
function renderTransfer(runtime: Runtime): void {
  const { record, view, phase } = runtime;
  const busy = !!runtime.controller;
  const completedBytes = record.receipts.reduce((total, part) => total + part.size, 0);
  const inFlight = Array.from(runtime.loaded.values()).reduce((total, bytes) => total + bytes, 0);
  const bytes = record.completed ? record.size : Math.min(record.size, completedBytes + inFlight);
  view.name.textContent = record.name;
  const expiry = record.expiresAt ? ` · Session expires ${new Date(record.expiresAt).toLocaleDateString()}` : "";
  view.meta.textContent = formatBytes(record.size) + (record.completed ? " · Link ready" : expiry);
  const labels: Record<Phase, string> = { ready: "Ready", connecting: "Connecting", verifying: "Checking file", uploading: "Uploading", completing: "Finishing", paused: "Paused", complete: "Ready to share", error: "Needs attention", cancelling: "Cancelling" };
  view.status.textContent = labels[phase];
  view.status.className = `status${phase === "error" ? " error" : ""}`;
  view.progress.max = record.size || 1;
  view.progress.value = record.completed ? (record.size || 1) : bytes;
  view.progress.setAttribute("aria-label", `Upload progress for ${record.name}`);
  view.detail.textContent = phase === "verifying" ? `Verified ${runtime.verified} of ${runtime.verificationTotal} saved chunks against your file` : `${formatBytes(bytes)} of ${formatBytes(record.size)}${record.size ? ` · ${Math.floor(bytes / record.size * 100)}%` : record.completed ? " · 100%" : ""}`;
  view.message.textContent = runtime.message;
  view.message.hidden = !runtime.message;
  view.message.className = `transfer-message${phase === "error" ? " error" : ""}`;
  view.resume.hidden = record.completed || busy;
  view.resume.textContent = runtime.file ? (record.receipts.length ? "Resume upload" : "Start upload") : "Check / resume";
  view.resume.disabled = !supported || !storageHealthy || !password || (!!active && active !== runtime) || adding;
  view.pause.hidden = !busy || phase === "cancelling";
  view.pause.disabled = !!runtime.controller?.signal.aborted;
  view.cancel.hidden = record.completed;
  view.cancel.disabled = !supported || !storageHealthy || !password || phase === "cancelling" || (!!active && active !== runtime) || adding;
  view.reselect.hidden = record.completed || busy || !!runtime.file;
  view.picker.disabled = !supported || !storageHealthy;
  view.linkRow.hidden = !record.completed;
  view.download.hidden = !record.completed;
  view.forget.hidden = !record.completed && phase !== "error";
  view.forget.disabled = busy || !!active;
  if (record.url) {
    view.link.value = record.url;
    view.download.href = record.url;
  }
}

function createRuntime(record: TransferRecord, file?: File): Runtime {
  const element = make("article", "transfer");
  const heading = make("div", "file-heading");
  const title = make("div");
  const name = make("h3", "filename", record.name);
  const meta = make("p", "file-meta");
  title.append(name, meta);
  const status = make("span", "status");
  status.setAttribute("role", "status");
  heading.append(title, status);
  const progress = make("progress");
  const detail = make("p", "progress-detail");
  const message = make("p", "transfer-message");
  message.setAttribute("role", "status");
  const actions = make("div", "actions");
  const runtime = { record, file, phase: record.completed ? "complete" : "paused", message: record.completed ? "" : "Reselect the original file to resume. Existing chunks will be verified before they are reused.", loaded: new Map(), verified: 0, verificationTotal: 0 } as Runtime;
  if (file) { runtime.phase = "ready"; runtime.message = ""; }
  const resume = button("Resume upload", "", () => { void start(runtime); });
  const pause = button("Pause", "secondary", () => {
    runtime.controller?.abort();
    runtime.message = "Pausing… saved chunks will be kept.";
    renderAll();
  });
  const cancel = button("Cancel upload", "danger", () => { void cancelTransfer(runtime); });
  const download = make("a", "", "Download");
  download.referrerPolicy = "no-referrer";
  const forget = button("Forget history", "secondary", () => { void forgetTransfer(runtime); });
  actions.append(resume, pause, cancel, download, forget);
  const reselect = make("label", "reselect", "Reselect the original file to continue:");
  const picker = make("input");
  picker.type = "file";
  picker.setAttribute("aria-label", `Reselect ${record.name}`);
  picker.addEventListener("change", () => {
    const file = picker.files?.[0];
    if (!file) return;
    if (file.size !== runtime.record.size) {
      runtime.phase = "error";
      runtime.message = "This file has a different size. Select the original file; no saved chunks have been reused.";
      picker.value = "";
    } else {
      runtime.file = file;
      runtime.phase = "ready";
      runtime.message = file.name !== record.name || file.lastModified !== record.lastModified ? "The name or modification date differs. Every existing chunk will be checked before resuming." : "File selected. Resume to verify all existing chunks.";
    }
    renderAll();
  });
  reselect.append(picker);
  const linkRow = make("div", "link-row");
  const link = make("input");
  link.type = "text";
  link.readOnly = true;
  link.setAttribute("aria-label", `Download link for ${record.name}`);
  link.addEventListener("focus", () => link.select());
  const copy = button("Copy link", "secondary", () => { void copyLink(runtime, copy); });
  linkRow.append(link, copy);
  element.append(heading, progress, detail, message, actions, reselect, linkRow);
  runtime.view = { element, name, meta, status, progress, detail, message, resume, pause, cancel, reselect, picker, linkRow, link, download, forget };
  runtimes.set(record.id, runtime);
  transfers.append(element);
  renderTransfer(runtime);
  return runtime;
}

async function copyLink(runtime: Runtime, copy: HTMLButtonElement): Promise<void> {
  try {
    await navigator.clipboard.writeText(runtime.record.url!);
    copy.textContent = "Copied";
    setTimeout(() => { copy.textContent = "Copy link"; }, 2000);
  } catch {
    runtime.view.link.focus();
    runtime.view.link.select();
    runtime.message = "Clipboard access is unavailable. The link is selected — copy it with your keyboard or the selection menu.";
    renderAll();
  }
}
function storageFailure(error: unknown): void {
  if (!(error instanceof StorageError)) return;
  storageHealthy = false;
  for (const runtime of runtimes.values()) runtime.controller?.abort();
  showNotice(error.message);
  renderAll();
}
function clearPassword(): void {
  password = "";
  passwordInput.value = "";
  for (const runtime of runtimes.values()) runtime.controller?.abort();
  showNotice("The upload password was rejected. Enter it again to continue. Saved transfer history has been kept.");
  passwordInput.focus();
  renderAll();
}

class ApiError extends Error {
  constructor(readonly status: number, message: string) { super(message); this.name = "ApiError"; }
}
class FileMismatchError extends Error {}
async function sleep(ms: number, signal: AbortSignal): Promise<void> {
  checkAbort(signal);
  let resolve!: () => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<void>((done, fail) => { resolve = done; reject = fail; });
  const onAbort = () => { clearTimeout(timer); reject(abortError()); };
  const timer = setTimeout(resolve, ms);
  signal.addEventListener("abort", onAbort, { once: true });
  try { await promise; } finally { signal.removeEventListener("abort", onAbort); }
}
function hex(buffer: ArrayBuffer): string {
  return Array.from(new Uint8Array(buffer), byte => byte.toString(16).padStart(2, "0")).join("");
}
async function api<T>(path: string, method: "GET" | "POST" | "DELETE", signal: AbortSignal, data?: unknown): Promise<T> {
  const body = data === undefined ? undefined : JSON.stringify(data);
  const bodyHash = body === undefined ? EMPTY_SHA256 : hex(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(body)));
  for (let attempt = 0; ; attempt++) {
    checkAbort(signal);
    if (!password) throw new Error("Enter the upload password before continuing.");
    try {
      const response = await fetch(path, {
        method, signal, credentials: "same-origin", cache: "no-store",
        headers: { "X-Upload-Password": password, "x-amz-content-sha256": bodyHash, ...(body === undefined ? {} : { "Content-Type": "application/json" }) },
        body,
      });
      if (response.status === 401) {
        clearPassword();
        throw new ApiError(401, "The upload password was rejected. Enter it again to continue.");
      }
      if (!response.ok) {
        let message = `Request failed (${response.status}).`;
        try {
          const result = await response.json() as { error?: unknown };
          if (typeof result.error === "string") message = result.error;
        } catch { /* Preserve the HTTP error if the response is not JSON. */ }
        throw new ApiError(response.status, message);
      }
      return await response.json() as T;
    } catch (error) {
      if (signal.aborted && !(error instanceof ApiError && error.status === 401)) throw abortError();
      const transient = error instanceof TypeError || (error instanceof ApiError && (error.status === 408 || error.status === 429 || error.status >= 500));
      if (!transient || attempt >= 2) throw error;
      await sleep(500 * 2 ** attempt, signal);
    }
  }
}
function safeDownloadURL(path: string): string {
  const url = new URL(path, location.origin);
  if (url.origin !== location.origin || !/^\/d\/[A-Za-z0-9_-]{43}$/.test(url.pathname) || url.search || url.hash) throw new Error("The server returned an invalid download link.");
  return url.href;
}
async function markComplete(runtime: Runtime, url: string): Promise<void> {
  runtime.record.url = safeDownloadURL(url);
  runtime.record.completed = true;
  await saveRecord(runtime.record);
  runtime.phase = "complete";
  runtime.message = "Ready to share. Anyone with this link can download the file.";
  runtime.file = undefined;
  runtime.loaded.clear();
  renderAll();
}
function applySession(record: TransferRecord, session: Session): void {
  if (session.id !== record.id || session.size !== record.size || session.name !== record.name || session.lastModified !== record.lastModified || session.partSize !== PART_SIZE) throw new Error("The server's upload metadata does not match this transfer. No chunks have been reused.");
  record.partSize = session.partSize;
  record.createdAt = session.createdAt;
  record.expiresAt = session.expiresAt;
}
async function getSession(runtime: Runtime, signal: AbortSignal): Promise<Session> {
  const path = `/api/uploads/${runtime.record.id}`;
  let session: Session;
  try {
    session = await api<Session>(path, "GET", signal);
  } catch (error) {
    if (!(error instanceof ApiError && error.status === 404)) throw error;
    const { id, name, size, lastModified } = runtime.record;
    session = await api<Session>("/api/uploads", "POST", signal, { id, name, size, lastModified });
    if (!session.completed) session = await api<Session>(path, "GET", signal);
  }
  applySession(runtime.record, session);
  return session;
}
function expectedPartSize(record: TransferRecord, number: number): number {
  return Math.min(PART_SIZE, record.size - (number - 1) * PART_SIZE);
}
function slice(file: File, number: number): Blob {
  return file.slice((number - 1) * PART_SIZE, Math.min(file.size, number * PART_SIZE));
}
async function checksum(blob: Blob, signal: AbortSignal): Promise<string> {
  checkAbort(signal);
  const buffer = await blob.arrayBuffer();
  checkAbort(signal);
  const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", buffer));
  checkAbort(signal);
  let value = "";
  for (const byte of digest) value += String.fromCharCode(byte);
  return btoa(value);
}
async function parallel<T>(items: T[], signal: AbortSignal, operation: (item: T) => Promise<void>): Promise<void> {
  let next = 0;
  let failed = false;
  let failure: unknown;
  async function worker(): Promise<void> {
    while (!failed && next < items.length) {
      checkAbort(signal);
      const item = items[next++];
      try { await operation(item); } catch (error) { failed = true; failure = error; }
    }
  }
  const results = await Promise.allSettled(Array.from({ length: Math.min(MAX_WORKERS, items.length) }, () => worker()));
  if (failed) throw failure;
  for (const result of results) if (result.status === "rejected") throw result.reason;
  checkAbort(signal);
}
async function reconcile(runtime: Runtime, parts: Receipt[], signal: AbortSignal): Promise<void> {
  const count = Math.ceil(runtime.record.size / PART_SIZE);
  const seen = new Set<number>();
  for (const part of parts) {
    if (!Number.isInteger(part.number) || part.number < 1 || part.number > count || seen.has(part.number) || part.size !== expectedPartSize(runtime.record, part.number) || typeof part.checksum !== "string" || !part.checksum || typeof part.etag !== "string" || !part.etag) throw new Error("Storage returned inconsistent chunk information. No saved chunks have been reused.");
    seen.add(part.number);
  }
  runtime.phase = "verifying";
  runtime.verified = 0;
  runtime.verificationTotal = parts.length;
  // Server parts are candidates, not receipts: none can be reused until locally hashed.
  runtime.record.receipts = [];
  await saveRecord(runtime.record);
  renderAll();
  const verified: Receipt[] = [];
  await parallel(parts, signal, async part => {
    const actual = await checksum(slice(runtime.file!, part.number), signal);
    if (actual !== part.checksum) throw new FileMismatchError(`The selected file does not match saved chunk ${part.number}. Choose the original file or cancel this transfer and start a new one.`);
    verified.push({ number: part.number, etag: part.etag, checksum: actual, size: part.size });
    runtime.verified++;
    scheduleRender();
  });
  runtime.record.receipts = verified.sort((a, b) => a.number - b.number);
  await saveRecord(runtime.record);
}
class PutError extends Error {
  constructor(readonly status: number, message: string) { super(message); this.name = "PutError"; }
}
function putPart(runtime: Runtime, part: SignedPart, blob: Blob, signal: AbortSignal): Promise<string> {
  checkAbort(signal);
  let resolve!: (value: string) => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<string>((done, fail) => { resolve = done; reject = fail; });
  const xhr = new XMLHttpRequest();
  const onAbort = () => { xhr.abort(); reject(abortError()); };
  signal.addEventListener("abort", onAbort, { once: true });
  try {
    xhr.open("PUT", part.url);
    // A fixed deadline would prevent 32 MiB chunks completing on slow uplinks.
    xhr.timeout = 0;
    // Never add defaults to a signed S3 request, especially auth or forbidden headers.
    for (const [name, value] of Object.entries(part.headers)) {
      if (!["x-amz-checksum-sha256", "content-type"].includes(name.toLowerCase())) throw new Error("The server requested an unsupported storage header.");
      xhr.setRequestHeader(name, value);
    }
    xhr.upload.onprogress = event => {
      runtime.loaded.set(part.number, Math.min(event.loaded, blob.size));
      scheduleRender();
    };
    xhr.onload = () => {
      if (xhr.status >= 200 && xhr.status < 300) {
        const etag = xhr.getResponseHeader("ETag");
        if (!etag) reject(new Error("Storage did not expose the chunk receipt. Check the bucket CORS configuration, then resume to reconcile this upload."));
        else resolve(etag);
      } else reject(new PutError(xhr.status, `Chunk upload failed (${xhr.status}).`));
    };
    xhr.onerror = () => reject(new PutError(0, "The connection to storage failed. Check your network and the storage CORS configuration, then resume."));
    xhr.onabort = () => reject(abortError());
    xhr.send(blob);
  } catch (error) { reject(error); }
  return promise.finally(() => {
    signal.removeEventListener("abort", onAbort);
    runtime.loaded.delete(part.number);
    scheduleRender();
  });
}
async function uploadPart(runtime: Runtime, number: number, signal: AbortSignal): Promise<void> {
  const blob = slice(runtime.file!, number);
  const hash = await checksum(blob, signal);
  let refreshed403 = false;
  for (let attempt = 0; ; attempt++) {
    checkAbort(signal);
    const signed = await api<{ parts: SignedPart[] }>(`/api/uploads/${runtime.record.id}/sign`, "POST", signal, { parts: [{ number, checksum: hash }] });
    const part = signed.parts[0];
    if (signed.parts.length !== 1 || part.number !== number || !part.url || !part.headers || !Object.entries(part.headers).some(([key, value]) => key.toLowerCase() === "x-amz-checksum-sha256" && value === hash)) throw new Error("The server returned an invalid chunk signature.");
    try {
      const etag = await putPart(runtime, part, blob, signal);
      checkAbort(signal);
      runtime.record.receipts.push({ number, etag, checksum: hash, size: blob.size });
      await saveRecord(runtime.record);
      scheduleRender();
      return;
    } catch (error) {
      if (signal.aborted) throw abortError();
      if (error instanceof PutError && error.status === 403 && !refreshed403) {
        refreshed403 = true;
      } else {
        const transient = error instanceof PutError && (error.status === 0 || error.status === 408 || error.status === 429 || error.status >= 500);
        if (!transient || attempt >= 2) throw error;
      }
      await sleep(500 * 2 ** Math.min(attempt, 2), signal);
    }
  }
}

async function transfer(runtime: Runtime, signal: AbortSignal): Promise<void> {
  const session = await getSession(runtime, signal);
  if (session.completed) {
    if (!session.url) throw new Error("The server did not return the completed file's link. Try Check / resume again.");
    await markComplete(runtime, session.url);
    return;
  }
  await saveRecord(runtime.record);
  if (runtime.record.size > 0 && !runtime.file) {
    runtime.phase = "paused";
    runtime.message = "Reselect the original file below, then resume. Every saved chunk will be checked before reuse.";
    return;
  }
  const parts = session.parts;
  if (!Array.isArray(parts)) throw new Error("The server did not return the current uploaded chunks. Try again before resuming.");
  await reconcile(runtime, parts, signal);
  checkAbort(signal);
  const received = new Set(runtime.record.receipts.map(part => part.number));
  const pending = Array.from({ length: Math.ceil(runtime.record.size / PART_SIZE) }, (_, index) => index + 1).filter(number => !received.has(number));
  runtime.phase = "uploading";
  runtime.message = "Keep this tab open while uploading. You can pause at any time.";
  renderAll();
  await parallel(pending, signal, number => uploadPart(runtime, number, signal));
  checkAbort(signal);
  runtime.phase = "completing";
  runtime.message = "Confirming the file with storage. If this is interrupted, Check / resume will recover the result.";
  renderAll();
  runtime.record.receipts.sort((a, b) => a.number - b.number);
  const receipts = runtime.record.receipts.map(({ number, etag, checksum }) => ({ number, etag, checksum }));
  // A lost completion response is safe: the API is idempotent and status detects the final object.
  const completed = await api<{ url: string }>(`/api/uploads/${runtime.record.id}/complete`, "POST", signal, { parts: receipts });
  await markComplete(runtime, completed.url);
}
async function locked(runtime: Runtime, action: (signal: AbortSignal) => Promise<void>, cancelling = false): Promise<void> {
  if (!supported || !storageHealthy || !password || active || runtime.controller) return;
  const controller = new AbortController();
  runtime.controller = controller;
  runtime.phase = cancelling ? "cancelling" : "connecting";
  runtime.message = cancelling ? "Stopping this upload and removing its incomplete chunks…" : "Checking the saved session with storage…";
  active = runtime;
  renderAll();
  try {
    await navigator.locks.request(`send-transfer-${runtime.record.id}`, { mode: "exclusive", ifAvailable: true }, async lock => {
      if (!lock) throw new Error("This transfer is active in another tab. Pause or close that tab before continuing here.");
      const latest = await loadRecord(runtime.record.id);
      if (!latest) throw new Error("This transfer was removed in another tab. Reload to refresh your history.");
      runtime.record = latest;
      if (latest.completed && !cancelling) {
        runtime.phase = "complete";
        runtime.file = undefined;
        runtime.message = "This transfer finished in another tab. Your link is ready.";
        return;
      }
      checkAbort(controller.signal);
      await action(controller.signal);
    });
  } catch (error) {
    storageFailure(error);
    if (error instanceof FileMismatchError) {
      runtime.file = undefined;
      runtime.view.picker.value = "";
    }
    if (error instanceof DOMException && error.name === "AbortError") {
      runtime.phase = "paused";
      runtime.message = password ? "Paused. Saved chunks are safe; resume whenever you're ready." : "Enter the upload password again, then resume.";
    } else {
      runtime.phase = "error";
      runtime.message = errorText(error);
      if (error instanceof ApiError && error.status === 410) runtime.message = "This upload has expired or was cancelled. Forget this entry and start a new upload.";
    }
  } finally {
    runtime.loaded.clear();
    runtime.controller = undefined;
    active = undefined;
    renderAll();
  }
}
async function start(runtime: Runtime): Promise<void> {
  if (runtime.operation || active || adding) return;
  runtime.operation = locked(runtime, signal => transfer(runtime, signal));
  try { await runtime.operation; } finally { runtime.operation = undefined; }
}
async function cancelTransfer(runtime: Runtime): Promise<void> {
  if (!password || (active && active !== runtime)) return;
  if (!confirm(`Cancel the upload of “${runtime.record.name}”? Saved incomplete chunks will be removed. A completed file will not be deleted.`)) return;
  runtime.controller?.abort();
  await runtime.operation;
  await locked(runtime, async signal => {
    try {
      // Resolve a possibly lost initiation response before aborting its stable id.
      if (!runtime.record.createdAt) await getSession(runtime, signal);
      await api(`/api/uploads/${runtime.record.id}`, "DELETE", signal);
    } catch (error) {
      if (!(error instanceof ApiError && (error.status === 404 || error.status === 410))) throw error;
    }
    await removeRecord(runtime.record.id);
    runtimes.delete(runtime.record.id);
    runtime.view.element.remove();
  }, true);
}
async function forgetTransfer(runtime: Runtime): Promise<void> {
  if (active || runtime.controller) return;
  if (!confirm(runtime.record.completed ? "Forget this link on this browser? The shared file will not be deleted." : "Forget local recovery history? This does not cancel the server upload; use Cancel upload to remove incomplete chunks.")) return;
  try {
    await navigator.locks.request(`send-transfer-${runtime.record.id}`, { ifAvailable: true }, async lock => {
      if (!lock) throw new Error("This transfer is active in another tab. Pause it there first.");
      await removeRecord(runtime.record.id);
      runtimes.delete(runtime.record.id);
      runtime.view.element.remove();
    });
  } catch (error) { storageFailure(error); showNotice(errorText(error)); }
  renderAll();
}
function selectFiles(files: File[]): void {
  const accepted: File[] = [];
  const rejected: string[] = [];
  for (const file of files) {
    if (file.size > MAX_SIZE) rejected.push(file.name);
    else accepted.push(file);
  }
  selectedFiles = accepted;
  selection.textContent = accepted.length ? `${accepted.length} ${accepted.length === 1 ? "file" : "files"} selected · ${formatBytes(accepted.reduce((sum, file) => sum + file.size, 0))}: ${accepted.map(file => file.name).join(", ")}` : "No files selected";
  if (rejected.length) showNotice(`These files exceed the 100 GiB per-file limit and were not selected: ${rejected.join(", ")}`);
  renderAll();
}
async function uploadSelected(): Promise<void> {
  if (!supported || !storageHealthy || !password || active || adding || !selectedFiles.length) return;
  adding = true;
  renderAll();
  const pending: Runtime[] = [];
  try {
    for (const file of selectedFiles) {
      // The stable id and metadata must be durable before the first initiation request.
      const record: TransferRecord = { id: crypto.randomUUID().replaceAll("-", ""), name: file.name, size: file.size, lastModified: file.lastModified, addedAt: Date.now(), receipts: [], completed: false };
      await saveRecord(record);
      pending.push(createRuntime(record, file));
    }
    selectedFiles = [];
    filePicker.value = "";
    selection.textContent = "No files selected";
  } catch (error) {
    storageFailure(error);
    showNotice(errorText(error));
  } finally {
    adding = false;
    renderAll();
  }
  for (const runtime of pending) {
    if (!storageHealthy || !password || active) break;
    await start(runtime);
    if (!runtime.record.completed) break;
  }
}

accessForm.addEventListener("submit", event => {
  event.preventDefault();
  if (!passwordInput.value) return;
  password = passwordInput.value;
  passwordInput.value = "";
  showNotice("");
  renderAll();
});
filePicker.addEventListener("change", () => selectFiles(Array.from(filePicker.files ?? [])));
uploadButton.addEventListener("click", () => { void uploadSelected(); });
for (const type of ["dragenter", "dragover"]) dropZone.addEventListener(type, event => { event.preventDefault(); dropZone.classList.add("dragging"); });
for (const type of ["dragleave", "drop"]) dropZone.addEventListener(type, event => { event.preventDefault(); dropZone.classList.remove("dragging"); });
dropZone.addEventListener("drop", event => {
  if (!supported || !storageHealthy) return;
  const files = Array.from((event as DragEvent).dataTransfer?.files ?? []);
  selectFiles(files);
});
// Closing a page never cancels the server-side multipart upload.
window.addEventListener("beforeunload", event => {
  if (!active) return;
  event.preventDefault();
  event.returnValue = "";
});

async function boot(): Promise<void> {
  try {
    if (!window.isSecureContext || !crypto.subtle || !crypto.randomUUID || !navigator.locks || !globalThis.XMLHttpRequest || !globalThis.File || !Blob.prototype.arrayBuffer) throw new Error("This browser cannot safely resume uploads. Use a current Chrome, Edge, Firefox, or Safari browser over HTTPS, with Web Locks, Web Crypto, and browser storage enabled. Uploading is disabled to prevent conflicting transfers.");
    const records = await openHistory();
    for (const record of records.sort((a, b) => b.addedAt - a.addedAt)) createRuntime(record);
    supported = true;
  } catch (error) {
    storageFailure(error);
    showNotice(errorText(error));
    passwordInput.disabled = true;
    unlock.disabled = true;
  }
  renderAll();
}
void boot();
