# kagent controller startup backport

The upstream kagent scheduler can give up while Substrate is still
restoring a cold worker. A rejected start can then keep its one dispatch claim
and the worker indefinitely. The [startup incident](https://github.com/devantler-tech/platform/issues/6463)
records the production evidence.

`scheduled-startup.patch` applies to kagent 1.1.1 at commit
`1728858c3b60e94f5c637b3cd3227310f859ba94`. It gives cold startup time to
finish within the router budget. If no task was accepted, the scheduler
releases the empty runtime through the session lifecycle with a matching
execution lease. The session row lock fences late task saves. A live dispatch
reservation or any task or checkpoint history blocks cleanup. The scheduler
keeps the claim when a response is uncertain and recovers accepted work from
history. The recovery window uses the runtime reservation time. Pending
executions still get a dispatch attempt within their configured execution
deadline, and accepted tasks keep that deadline.

A run that passes its deadline is asked to cancel for ten more minutes, so a
healthy run can stop and save its results. If its task is still active after
that, or cancellation keeps failing, the scheduler deletes the session with
force, which ends the turn and frees the worker, and records the execution as
timed out. Runs that finished, or that wait for input, are recorded as before
and keep their session.

The publisher tests the patch, replaces the controller binary in the pinned
upstream runtime image, and signs the verified image digest from `main`.
Deploy the reviewed digest together with the matching kagent Helm chart after
publication. At every kagent update, also look through the high findings of the image
scan for the controller and the agent images. The scan blocks critical ones with
a fix; the others need a person to judge them.

Return to the upstream image once a supported release handles cold startup,
safe recovery of unused worker assignments, and rejected dispatches.
[kagent scheduler tracking](https://github.com/kagent-dev/kagent/issues/3727)
