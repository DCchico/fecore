# Optional asynchronous publication

This design is not implemented, not built, and not enabled. The 04D repair publishes a sole copy only when a new caller is blocked because every idle replica is reserved. The flag for background publication after every update is absent. With the flag absent, the repair still has to make progress.

## Proposal

After a direct update returns, a background task may serialize that object and write the shared-memory copy without waiting for the next reader. The business call returns when the in-process object is committed. The publication completion is a separate record.

## Requirements if it is ever built

- Default off. A missing flag is off.
- The sole-copy reservation stays until the background publication is acknowledged. An old acknowledgement, a different namespace, or a different workflow generation cannot clear it.
- Cancellation and a restarted container must not apply a late acknowledgement to a newer reservation.
- Foreground latency, offer-window function-pool CPU, and background drain are separate measurements. Background bytes are not hidden inside the foreground call and are not omitted from the experiment.
- Execution claims, sole-copy reservation intervals, and publication activity stay distinct. A container that is still reserved is not counted as free.
- It does not raise the replica budget, remove ordering, or extend the 60-second client deadline.
- It is not required for the Social gate. It must not be turned on to explain a passing gate.

## Cost

Background publication spends serialization, CPU, and a shared-memory write that pure reuse avoids. It can free a replica sooner and can also reduce the amount of I/O that reuse eliminates. Neither latency nor goodput is guaranteed to improve.

## Branch

`codex/optional-async-publication-design-328306` is the design record. It does not contain the provider repair. The repair is `codex/social-reservation-fix-328306` at `ff79c7db5742b9d1dab2e7799dfd7790ce31e35c`.
