package main

import (
	"bytes"
	"fmt"
	"math"
	"regexp"
	"strconv"
)

// Portal migration 40 creates both the slot and the lease history.
const workLeaseSchemaVersion = 40

var restoreInstancePattern = regexp.MustCompile(`^restore-[1-9][0-9]*$`)

const sourceWorkFenceSQL = `BEGIN READ ONLY;
SELECT issued_fence FROM public.portal_work_lease_slot WHERE singleton AND NOT pg_is_in_recovery();
COMMIT;`

const verifyRecoveredWorkFenceSQL = `BEGIN READ ONLY;
SELECT issued_fence FROM public.portal_work_lease_slot WHERE singleton AND NOT pg_is_in_recovery()
  AND NOT EXISTS (
    SELECT 1 FROM public.portal_work_leases
    WHERE released_at IS NULL AND expires_at > clock_timestamp()
  );
COMMIT;`

const recoverWorkFenceSQL = `BEGIN;
SET LOCAL lock_timeout='3s';
SET LOCAL statement_timeout='5s';
DO $recovery$
DECLARE
  source_fence constant bigint := %d;
  restored_fence bigint;
  closed_at timestamptz;
BEGIN
  SELECT issued_fence INTO STRICT restored_fence
    FROM public.portal_work_lease_slot WHERE singleton FOR UPDATE;
  IF restored_fence < 0 OR restored_fence > source_fence OR EXISTS (
    SELECT 1 FROM public.portal_work_leases WHERE fence > restored_fence
  ) THEN
    RAISE EXCEPTION 'inconsistent restored work fence';
  END IF;
  closed_at := clock_timestamp();
  UPDATE public.portal_work_leases SET released_at=closed_at
    WHERE released_at IS NULL AND expires_at > closed_at;
  UPDATE public.portal_work_lease_slot SET issued_fence=source_fence WHERE singleton;
END;
$recovery$;
COMMIT;`

func parseWorkFence(raw []byte) (int64, error) {
	text := string(bytes.TrimSpace(raw))
	fence, err := strconv.ParseInt(text, 10, 64)
	if err != nil || fence < 0 || fence == math.MaxInt64 || strconv.FormatInt(fence, 10) != text {
		return 0, errRefused
	}
	return fence, nil
}

// Capture the original primary's fence before creating a restore.
func (k client) readWorkFence(livePrimary string) (int64, error) {
	raw, err := k.portalSQL(sourceNamespace, livePrimary, sourceWorkFenceSQL)
	if err != nil {
		return 0, err
	}
	return parseWorkFence(raw)
}

// The protected rehearsal has already verified the source, the backup,
// the run-owned restore and its isolation policy. Only the restore can receive
// the write.
func (k client) proveWorkLeaseRecovery(run, restorePrimary string, fence int64) error {
	if !digits.MatchString(run) || !restoreInstancePattern.MatchString(restorePrimary) || fence < 0 || fence == math.MaxInt64 {
		return errRefused
	}
	namespace := restorePrefix + run
	if _, err := k.portalSQL(namespace, restorePrimary, fmt.Sprintf(recoverWorkFenceSQL, fence)); err != nil {
		return err
	}
	raw, err := k.portalSQL(namespace, restorePrimary, verifyRecoveredWorkFenceSQL)
	if err != nil {
		return err
	}
	recovered, err := parseWorkFence(raw)
	if err != nil || recovered != fence {
		return errRefused
	}
	return nil
}
