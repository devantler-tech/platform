# Input is one bounded API observation from the mail-check reader.
def instant:
  if type == "string" then try (sub("\\.[0-9]+Z$"; "Z") | fromdateiso8601) catch null
  else null end;
def nonempty_string: type == "string" and length > 0;
def terminal: (.type == "Complete" or .type == "Failed") and .status == "True";
def mail_signal($signal):
  {route:"mail-drift-check",state:$signal,observedAt:$observed_at,complete:($signal == "healthy")};
def bound_job($owner):
  any(.metadata.ownerReferences[]?;
      .apiVersion == "batch/v1" and .kind == "CronJob" and .controller == true
      and .name == "private-mail-drift-check" and .uid == $owner);
def terminal_readback:
  if (.status.conditions | type) != "array" and .status.conditions != null then
    [{valid:false}]
  else
    [.status.conditions[]? | select(terminal)] as $terminal
    | if ($terminal | length) == 0 then []
      elif ($terminal | length) != 1 then [{valid:false}]
      else
        ($terminal[0].lastTransitionTime | instant) as $finished
        | ((.metadata.annotations["batch.kubernetes.io/cronjob-scheduled-timestamp"] // .metadata.creationTimestamp) | instant) as $scheduled
        | [{valid:($finished != null and $scheduled != null and $scheduled <= $finished),
            scheduled:$scheduled,finished:$finished,failed:($terminal[0].type == "Failed")}]
      end
  end;
def classify($now):
  if .cronHTTP == 404 then mail_signal("firing")
  elif .cronHTTP != 200 or .jobsHTTP != 200
       or (.cron | .apiVersion != "batch/v1" or .kind != "CronJob"
           or .metadata.namespace != "private-mail" or .metadata.name != "private-mail-drift-check"
           or (.metadata.uid | nonempty_string | not)
           or ((.spec.failedJobsHistoryLimit // 1) | type != "number" or floor != . or . < 1))
       or (.jobs | .apiVersion != "batch/v1" or .kind != "JobList" or
           ((.metadata.continue // "") != "") or (.items | type != "array"))
  then mail_signal("unknown")
  else
    .cron.metadata.uid as $owner
    | (.cron.metadata.creationTimestamp | instant) as $created
    | [.jobs.items[] | select(bound_job($owner)) | terminal_readback[]] as $runs
    | if $created == null or $created > $now
         or any($runs[]; (.valid | not) or .scheduled < $created or .finished > $now)
      then mail_signal("unknown")
      elif ($runs | length) == 0 then
        if ($now - $created) >= 9000 then mail_signal("firing") else mail_signal("unknown") end
      else
        ($runs | sort_by(.scheduled) | reverse) as $ordered
        | $ordered[0] as $latest
        | if $ordered[1].scheduled == $latest.scheduled then mail_signal("unknown")
          elif ($now - $latest.finished) >= 9000 or $latest.failed then mail_signal("firing")
          else mail_signal("healthy")
          end
      end
  end
;
($observed_at | instant) as $now
| if $now == null then error("invalid observation time")
  else try classify($now) catch mail_signal("unknown")
  end
