-- Run after Rule type normalization and after all older assignment writers have drained.
BEGIN;

DO $$
DECLARE
    channel_ids text[];
BEGIN
    -- Remember exactly the live Channels we lock, excluding later creations.
    -- Use the same lock order and strength as the writer.
    SELECT ARRAY(
        SELECT id
        FROM notification_channels
        WHERE deleted_at IS NULL
        ORDER BY id
        FOR NO KEY UPDATE
    ) INTO channel_ids;

    -- A separate statement sees assignments committed while waiting for a Channel lock.
    WITH filters AS (
        SELECT c.id,
               COALESCE(jsonb_agg(DISTINCT r.type COLLATE "C" ORDER BY r.type COLLATE "C")
                        FILTER (WHERE r.type IS NOT NULL), '[]'::jsonb) AS expected
        FROM notification_channels c
        LEFT JOIN notification_channel_rules a ON a.notification_channel_id = c.id
        LEFT JOIN notification_rules r ON r.id = a.notification_rule_id
            AND r.namespace = c.namespace AND r.deleted_at IS NULL
        WHERE c.id = ANY(channel_ids)
        GROUP BY c.id
    )
    UPDATE notification_channels c
    SET event_type_filter = f.expected
    FROM filters f
    WHERE c.id = f.id AND c.event_type_filter IS DISTINCT FROM f.expected;
END;
$$;

COMMIT;
