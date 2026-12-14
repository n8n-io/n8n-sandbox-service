// A minimal code runtime for e2e tests. It is not the n8n runtime.
//
// The runtime exchanges control messages with the code daemon on FD 3.
// Each message is a single line of JSON.
//
// For each task, the runtime reads {"code": "..."} from in/task.json.
// It runs the code as the body of an async function with `require` and
// `console`. It writes the result and console output to out/result.json.
//
// Each task runs in its own worker thread. A cancel terminates the thread,
// so the task runs no more code when the runtime replies "cancelled".
"use strict";

const fs = require("node:fs");
const net = require("node:net");
const path = require("node:path");
const readline = require("node:readline");
const { Worker, isMainThread, parentPort, workerData } = require("node:worker_threads");

const AsyncFunction = (async () => {}).constructor;
const maxErrorMessage = 4096;

const errorMessage = (error) => String(error && error.message ? error.message : error).slice(0, maxErrorMessage);

// Runs in the task's worker thread. Returns the message the runtime sends.
async function runTask(dir) {
	const lines = [];
	const log = (...args) => lines.push(args.map(String).join(" "));
	const taskConsole = { log, info: log, warn: log, error: log, debug: log };
	const writeResult = (value) =>
		fs.writeFileSync(path.join(dir, "out", "result.json"), JSON.stringify({ result: value, console: lines }));
	try {
		const { code } = JSON.parse(fs.readFileSync(path.join(dir, "in", "task.json"), "utf8"));
		const result = await new AsyncFunction("require", "console", code)(require, taskConsole);
		writeResult(result);
		return { type: "done" };
	} catch (error) {
		try {
			writeResult(null);
		} catch {
			// The error message below still ends the task.
		}
		return { type: "error", error: { message: errorMessage(error) } };
	}
}

function serveControl() {
	const control = new net.Socket({ fd: 3, readable: true, writable: true });
	const send = (message) => control.write(`${JSON.stringify(message)}\n`);
	const workersByTaskId = new Map();

	// Reports the task's end once. A task that was cancelled reports nothing.
	const finish = (taskId, worker, message) => {
		if (workersByTaskId.get(taskId) !== worker) return;
		workersByTaskId.delete(taskId);
		send({ ...message, taskId });
	};

	const startTask = (taskId, dir) => {
		const worker = new Worker(__filename, { workerData: { dir } });
		workersByTaskId.set(taskId, worker);
		worker.once("message", (message) => finish(taskId, worker, message));
		worker.once("error", (error) => finish(taskId, worker, { type: "error", error: { message: errorMessage(error) } }));
		worker.once("exit", () => finish(taskId, worker, { type: "error", error: { message: "task ended without a result" } }));
	};

	const cancelTask = (taskId) => {
		const worker = workersByTaskId.get(taskId);
		if (!worker) return;
		workersByTaskId.delete(taskId);
		void worker.terminate().then(() => send({ type: "cancelled", taskId }));
	};

	readline.createInterface({ input: control }).on("line", (line) => {
		const message = JSON.parse(line);
		if (message.type === "start") startTask(message.taskId, message.dir);
		if (message.type === "cancel") cancelTask(message.taskId);
	});
	control.on("close", () => process.exit(0));

	send({ type: "ready" });
}

if (isMainThread) {
	serveControl();
} else {
	void runTask(workerData.dir).then((message) => parentPort.postMessage(message));
}
