import { readNdjsonLines } from '../../sdk/src/ndjson.ts';
import { randomUUID } from './node-crypto.js';

const $ = (selector) => document.querySelector(selector);

// The SDK uploads a Node Readable. Use browser multipart encoding instead.
async function runTask(baseUrl, apiKey, sandboxId, taskInput, signal, log) {
  const spec = { taskId: randomUUID(), timeoutMs: $('#code-timeout').valueAsNumber };
  const body = new FormData();
  body.append('spec', JSON.stringify(spec));
  body.append('input', new Blob([taskInput], { type: 'application/json' }), 'task.json');
  const response = await fetch(`${baseUrl}/code/sandboxes/${encodeURIComponent(sandboxId)}/tasks`, {
    method: 'POST',
    headers: { 'X-Api-Key': apiKey },
    body,
    signal,
  });
  if (!response.ok) {
    throw new Error(`${response.status}: ${await response.text() || response.statusText}`);
  }
  for await (const line of readNdjsonLines(response.body)) {
    signal.throwIfAborted();
    const event = JSON.parse(line);
    log(JSON.stringify(event, null, 2), event.type === 'error' ? 'error' : '');
    if (event.type === 'done' || event.type === 'error') return;
  }
  throw new Error('Task stream ended without a result');
}

export function setupCodeSandboxes(getClient, baseUrlInput, apiKeyInput) {
  const output = $('#code-output');
  const openButton = $('#code-open');
  const runButton = $('#code-run');
  const deleteButton = $('#code-delete');
  const cancelButton = $('#code-cancel');
  let active = null;
  let controller = null;
  let connectionVersion = 0;

  function switchMode(mode) {
    document.body.classList.toggle('code-mode', mode === 'code');
    $('#general-tab').setAttribute('aria-pressed', mode === 'general');
    $('#code-tab').setAttribute('aria-pressed', mode === 'code');
  }

  $('#general-tab').addEventListener('click', () => switchMode('general'));
  $('#code-tab').addEventListener('click', () => switchMode('code'));

  function log(message, className = '') {
    const line = document.createElement('div');
    line.className = className;
    line.textContent = message;
    output.appendChild(line);
    output.scrollTop = output.scrollHeight;
  }

  function updateControls() {
    openButton.disabled = !!controller;
    runButton.disabled = deleteButton.disabled = !active || !!controller;
    cancelButton.disabled = !controller;
    $('#code-active').textContent = active
      ? `${active.name} · ${active.runtime} ${active.runtimeVersion} · ${active.id}`
      : 'Create or open a sandbox by name.';
  }

  function resetConnection() {
    connectionVersion++;
    controller?.abort();
    active = null;
    output.replaceChildren();
    updateControls();
  }

  baseUrlInput.addEventListener('input', resetConnection);
  apiKeyInput.addEventListener('input', resetConnection);
  cancelButton.addEventListener('click', () => controller?.abort());

  async function perform(message, action) {
    if (controller) return;
    if (!apiKeyInput.value.trim()) {
      log('Enter an API key first', 'error');
      return;
    }
    const requestVersion = connectionVersion;
    controller = new AbortController();
    updateControls();
    log(message);
    try {
      await action(controller.signal);
    } catch (error) {
      if (requestVersion !== connectionVersion) return;
      log(controller.signal.aborted ? 'Request cancelled' : error.message, 'error');
    } finally {
      controller = null;
      updateControls();
    }
  }

  $('#code-create').addEventListener('submit', (event) => {
    event.preventDefault();
    const settings = {
      name: $('#code-name').value.trim(),
      runtime: $('#code-runtime').value,
      runtimeVersion: $('#code-version').value.trim(),
      maxConcurrency: $('#code-concurrency').valueAsNumber,
      memoryMb: $('#code-memory').valueAsNumber,
    };
    perform(`Opening ${settings.name}...`, async (signal) => {
      const sandbox = await getClient().createCodeSandbox({ ...settings, signal });
      signal.throwIfAborted();
      active = { ...settings, id: sandbox.id };
      log(`${sandbox.created ? 'Created' : 'Reused'} ${sandbox.id}: ${JSON.stringify(sandbox.limits)}`);
    });
  });

  deleteButton.addEventListener('click', () => {
    perform(`Deleting ${active.name}...`, async (signal) => {
      await getClient().deleteCodeSandbox(active.id, { signal });
      signal.throwIfAborted();
      active = null;
      log('Sandbox deleted');
    });
  });

  $('#code-task').addEventListener('submit', (event) => {
    event.preventDefault();
    if (!active) return;
    perform(`Running task in ${active.name}...`, async (signal) => {
      const code = $('#code-editor').value;
      const raw = $('#code-raw').checked;
      if (raw) JSON.parse(code);
      const input = raw ? code : JSON.stringify({ code });
      const baseUrl = baseUrlInput.value.trim().replace(/\/+$/, '');
      await runTask(baseUrl, apiKeyInput.value.trim(), active.id, input, signal, log);
    });
  });
}
