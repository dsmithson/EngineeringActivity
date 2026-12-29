--liquibase formatted sql

-- Included before 004 on purpose. 004's refresh deletes and recreates the fixture
-- identities, and board fixtures (006b) reference them as assignees, so the board fixtures
-- must go first. 006b recreates them later in the same update. The table does not exist yet
-- the first time this runs.

--changeset dashboard:003b-board-seed-reset context:@dev-seed runAlways:true splitStatements:false
DO $$
BEGIN
    IF to_regclass('work_item_snapshot') IS NOT NULL THEN
        DELETE FROM work_item_snapshot WHERE organization = 'fixture' AND project = 'FIXTURE';
    END IF;
END
$$;
