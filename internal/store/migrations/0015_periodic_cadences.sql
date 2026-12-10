-- Monthly / quarterly / annual periodic inquiries.
--
-- cadence is '' for a one-off case. Everything periodic before this
-- migration was annual by definition, including a linked edition
-- whose flag had later been turned off, so those cases become
-- 'annual' and the legacy is_periodic flag is resynchronised.
--
-- The anchor days remember the day-of-month a deadline was set for.
-- Advancing 2027-01-31 monthly clamps to 2027-02-28, and the anchor
-- (31) brings the following edition back to 2027-03-31 instead of
-- drifting to the 28th forever. A person changing a deadline resets
-- its anchor to the new day.

ALTER TABLE cases ADD COLUMN cadence TEXT NOT NULL DEFAULT ''
    CHECK (cadence IN ('', 'monthly', 'quarterly', 'annual'));
ALTER TABLE cases ADD COLUMN deadline_anchor_day INTEGER NOT NULL DEFAULT 0;
ALTER TABLE cases ADD COLUMN internal_deadline_anchor_day INTEGER NOT NULL DEFAULT 0;

UPDATE cases SET cadence = 'annual', is_periodic = 1
WHERE is_periodic = 1 OR series_id IS NOT NULL OR previous_case_id IS NOT NULL;
UPDATE cases SET deadline_anchor_day = COALESCE(CAST(strftime('%d', deadline) AS INTEGER), 0)
WHERE deadline IS NOT NULL AND deadline <> '';
UPDATE cases SET internal_deadline_anchor_day = COALESCE(CAST(strftime('%d', internal_deadline) AS INTEGER), 0)
WHERE internal_deadline IS NOT NULL AND internal_deadline <> '';
