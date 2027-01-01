-- Install in the database containing otel_logs. Grant the check account SELECT
-- on this view only, so matching text never needs to leave ClickHouse.
CREATE VIEW log_privacy_counts
DEFINER = CURRENT_USER SQL SECURITY DEFINER
AS
WITH
    toStartOfInterval(now(), INTERVAL 6 HOUR, 'UTC') AS window_end,
    '(?i)[a-z0-9._%+-]+@[a-z0-9][a-z0-9.-]*\\.[a-z]{2,}' AS email_pattern,
    '(^|[^0-9])(0[1-9]|[12][0-9]|3[01])(0[1-9]|1[0-2])[0-9]{2}-?[0-9]{4}([^0-9]|$)' AS cpr_pattern
SELECT
    if(match(ServiceName, '^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,127}$') AND NOT match(ServiceName, cpr_pattern), ServiceName, 'unknown') AS application,
    count() AS observed,
    countIf(match(Body, email_pattern) OR match(Body, cpr_pattern)) AS matches
FROM otel_logs
WHERE Timestamp >= window_end - INTERVAL 6 HOUR AND Timestamp < window_end
GROUP BY application;
