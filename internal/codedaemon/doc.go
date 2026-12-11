// Package codedaemon implements the runner-facing daemon inside a code sandbox.
//
// Invariants that the code does not make obvious:
//
//   - Each admitted task ID has one task in the registry. Its state only
//     moves forward: reserved, running, publishing, ended. Only an ID that
//     was never dispatched is freed for reuse. The task owns its lane and
//     directory. It frees them when it ends, unless the output store took
//     the directory.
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
