# Sandbox Playground

A browser-based UI for interacting with the sandbox service API. Useful for manually testing sandboxes without writing code.

## Features

- Create sandboxes (public egress)
- List, select, and delete sandboxes
- Execute commands in a selected sandbox with streaming output (stdout/stderr)
- Command history (arrow keys)
- Abort running commands with Ctrl+C
- Browse, view, edit and create files inside a sandbox

## Usage

```sh
npm install
npm start          # or: make playground from the repo root
```

Then open `http://localhost:5173` in your browser. The service must be running with `SANDBOX_API_ENABLE_CORS=true` (`make up` sets this).

Enter the **Base URL** of the sandbox service (default: `http://localhost:8080`) and your **API Key** in the sidebar, then create or select a sandbox to start.

## Code sandboxes

Choose **Code**, enter a name and click **Create or open**. The defaults match the `n8n-js` test runtime published by `make up`. For another deployment, enable `code` on the API and runners and select a published runtime and version.

Click **Run task** to stream events and results. The editor sends your code as the `code` field of `task.json`. Use **Raw task.json** for a custom payload. **Cancel** closes the stream to stop the task.

The API has no code sandbox list. Reopen a sandbox with the same name and settings, or click **Delete** to remove the active sandbox and stop its tasks. Switching tabs does not delete it.

![Code tab showing a JavaScript task and its result](code-sandbox.png)

## Settings persistence

The base URL and API key are saved to `localStorage` and restored on page load.
