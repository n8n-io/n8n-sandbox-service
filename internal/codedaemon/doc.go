// Package codedaemon implements the runner-facing daemon inside a code sandbox.
//
// Invariants that the code does not make obvious:
//
//   - The registry releases unused IDs. After dispatch it keeps the ID
//     even after the handler ends, so no other task can reuse it.
//   - The task releases its lane and directory when the handler ends.
//     If the output store accepts the directory, it takes over cleanup.
//   - All tasks share one worker. The supervisor starts it on first use and
//     never restarts it. Once it stops, the daemon is unhealthy.
//   - A deadline, a cancel request, or a closed task stream stops a task. The
//     execution sends the runtime a cancel message. If the runtime confirms
//     it, the worker keeps running. If the runtime does not reply within the
//     grace period, the execution kills the shared worker. Other running
//     tasks without a result then end with "crashed".
//   - If a write to the client fails, the handler stops streaming but waits
//     for the task to end before it frees the lane and the task directory.
package codedaemon
