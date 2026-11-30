// Package codedaemon implements the runner-facing daemon inside a code sandbox.
//
// Invariants that the code does not make obvious:
//
//   - All tasks share one worker. The supervisor starts it on first use and
//     never restarts it. Once it stops, the daemon is unhealthy.
//   - A cancel request or a closed task stream stops a task. The execution
//     sends the runtime a cancel message. If the runtime confirms it, the
//     worker keeps running. If the runtime does not reply before the task's
//     deadline, the execution kills the shared worker. A deadline also kills
//     the shared worker at once. Other running tasks without a result then
//     end with "crashed".
//   - If a write to the client fails, the handler stops streaming but waits
//     for the task to end before it frees the lane and the task directory.
package codedaemon
