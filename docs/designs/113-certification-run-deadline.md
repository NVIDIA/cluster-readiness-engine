# ADR-113: Certification Run-Level Deadline (`spec.runTimeout`)

> **Status:** Accepted

## Context

Every time bound NVCRE has today applies to one Job:

- `timeoutPerJob` on `ExecutionSpec`, checked per Job from `WorkloadStartTime` or the scheduling-blocked anchor.
- `measurementTimeout`, which starts only once a Job has succeeded.
- Stall detection, which is opt-in.

Nothing bounds a Certification as a whole. Categories run one after another, and each category's Workflow can run many Jobs in turn: groups queued behind `maxConcurrent`, `repeatCount` iterations, and diagnose-mode bisection. The longest a Certification can take is `timeoutPerJob` multiplied by all of those, so a caller who needs a wall-clock bound has to compute and enforce it from outside. AICR does that today. Issue [#521](https://github.com/NVIDIA/cluster-readiness-engine/issues/521) asks for the bound inside NVCRE.

## Decision

1. **Optional `spec.runTimeout` on `CertificationSpec`.** It sits at spec level beside `fabric` and `gangScheduler`, outside the inlined `CategoryOptions`, because it bounds the run rather than one category. The Certification spec is already immutable, so the timeout cannot be extended mid-run by editing the object.

2. **Restricted duration syntax.** Admission accepts one or more integer counts with unit `h`, `m`, `s`, or `ms` (pattern `^([0-9]+(h|m|s|ms))+$`), and CEL rejects an all-zero value. Offline `ValidateRunTimeout` uses `time.ParseDuration` and also requires a positive result. Fractional values such as `1.5h` and sub-millisecond units such as `100us` are rejected by the CRD even though `time.ParseDuration` accepts them. `timeoutPerJob` remains a `*metav1.Duration` with no pattern; the two are intentionally not identical.

3. **Anchor on `metadata.creationTimestamp`.** The absolute deadline is `creationTimestamp + runTimeout`. It is persisted, so a controller restart does not reset the clock. The reconciler requeues so it wakes at the deadline rather than one interval late.

4. **Propagate an absolute deadline to each child Workflow** as `spec.orchestration.execution.deadline`. The Certification stamps it when creating a Workflow and backfills a missing stamp on an already-active child at expiry. A non-zero child deadline is left alone.

5. **Enforce on the Workflow tier through the existing timeout path.** Past the deadline the Workflow:
   - starts no new group, iteration, group retry, or diagnose round;
   - fails running Jobs through the same path `timeoutPerJob` uses (`failJobWithTimeout`), with reason `RunDeadlineExceeded` instead of `JobTimedOut`, including the pod-drain barrier;
   - recovers a Job whose Create succeeded but whose group status write was lost, by adopting it before failing Pending groups;
   - marks remaining Pending groups Failed without launching them;
   - preserves Jobs and dependency objects so `nvcrectl certification report` can still read results.

6. **An unknown threshold verdict never becomes a pass.** The Job tier writes execution success before it collects measurements and evaluates CEL. Past the deadline a Job that is `Succeeded` with configured thresholds and no `ValidationFailed` condition is failed with `RunDeadlineExceeded` rather than completed as a succeeded group. Expiry stops the wait; it does not invent a pass.

7. **Certification tier.** Categories still Pending at the deadline become Failed with `RunDeadlineExceeded` without creating their Workflows. The Certification ends `Failed / RunDeadlineExceeded`. Recovery must not reopen a terminal deadline failure.

8. **Shorter than `timeoutPerJob` is allowed.** Admission does not reject a `runTimeout` shorter than `timeoutPerJob`. The run deadline wins: it is a wall-clock bound on the whole run, and a caller who sets it shorter is asking for that cut-off.

9. **`WorkloadRun` shares `ExecutionSpec.Deadline` through the CRD**, under `spec.overrides[].orchestration.execution`. Setting `execution` wholesale in an override also replaces `timeoutPerJob` and `maxConcurrent`. This PR does not add a WorkloadRun-level `runTimeout` sibling of Certification's field; callers who need a WorkloadRun wall-clock bound set `deadline` deliberately and include the other execution fields they intend to keep.

10. **Reports.** The human and JSON reports surface the Certification and Workflow `Failed` messages that name the deadline, copy that message onto categories that never got a Workflow, and list Pending groups cut off without a JobRef as failed groups when the Workflow failed for `RunDeadlineExceeded`.

## Implementation

- **API (`api/v1alpha1`):** `RunTimeout string` on `CertificationSpec` with MaxLength, Pattern, and XValidation; `Deadline *metav1.Time` on `ExecutionSpec` (shared by Workflow and WorkloadRun overrides). Regenerate CRDs and deepcopy via `make manifests generate`.
- **Certification controller:** `certificationDeadline`, `handleRunDeadlineExceeded`, pending-category failure, deadline stamp/backfill on Workflow create, non-recovery of terminal `RunDeadlineExceeded`.
- **Workflow controller:** `isDeadlineExceeded`, `clampRequeueToDeadline`, `failJobForDeadline`, `failWorkflowForDeadline`, `adoptOrphanedDeadlineJobs`, deadline checks before launch and before Job create, running-group teardown before namespace-access waits, threshold-awaiting failure at expiry, diagnose HealthyNodes collection before deadline failure.
- **Reports (`pkg/report`):** Summary prints `FailureReason`; categories without a Workflow inherit the cert deadline message; `buildFailedGroups` includes Job-less groups cut off by the run deadline.
- **Tests:** Controller goldens under `pkg/controller/testdata/{certification,workflow}-run-deadline/`, including awaiting-thresholds and orphaned-Job cases; one integration case under `cmd/integration/testdata/reconcile/`.

## Rationale

A run-level deadline has to live above the Job tier because the work it cuts off is the sequencing of categories, groups, retries, and diagnose rounds. Putting the absolute deadline on the Workflow keeps enforcement next to the existing `timeoutPerJob` path and keeps results for the report. Failing an unevaluated threshold at expiry is required for the deadline to be safe: otherwise a Certification that blew its budget can still report PASSED.

## Consequences

- Callers can bound a Certification with one field and get a distinct `RunDeadlineExceeded` reason at every tier.
- A run that expires while measurements are still pending fails rather than passes.
- Post-deadline drain and seal waits keep the normal Job requeue interval; only the pre-expiry clamp wakes the Workflow at the deadline.
- Rolling back the controller before deadline-enabled work has drained can retry a Job the newer controller already stopped for `RunDeadlineExceeded`, because older builds do not recognise that reason. Drain or delete those runs before a controller-first rollback.
- WorkloadRun override authors who set `execution.deadline` must also set every other `execution` field they intend to keep.

## Alternatives Considered

- **`activeDeadlineSeconds` naming:** Rejected. The rest of the spec uses Go-style duration strings (`timeoutPerJob`, `measurementTimeout`).
- **Delete the Workflow at expiry:** Rejected. Deletion would drop the results the report reads. Failing in place through the timeout path keeps them.
- **Wait for threshold evaluation past the deadline:** Rejected. The wait is bounded only by `measurementTimeout`, and a deadline exists specifically to cut off a run that is already taking too long.
- **CEL rejecting `runTimeout` shorter than `timeoutPerJob`:** Rejected. The fields answer different questions; the run deadline is allowed to win.
- **Dedicated WorkloadRun `runTimeout`:** Deferred. The shared `ExecutionSpec.Deadline` already reaches WorkloadRun overrides; a top-level field can be added later if callers need Certification-style anchoring on WorkloadRun creation time.

## Notes

- Issue #521 also asked that the report show the deadline and which categories and groups it cut off; Decision 10 covers that with the existing Failed messages rather than new status fields.
- Controller-first upgrades remain the documented order: install CRDs that admit `runTimeout` and `deadline` before enabling them on live objects.

## References

- https://github.com/NVIDIA/cluster-readiness-engine/issues/521
- `api/v1alpha1/certification_types.go`
- `api/v1alpha1/workflow_types.go`
- `pkg/controller/certification_controller.go`
- `pkg/controller/workflow_controller.go`
- `pkg/report/report.go`
- `docs/api-reference/certification.md`
- `docs/api-reference/job.md`
- `docs/how-to-guides/interpret-results.md`
