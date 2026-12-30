--liquibase formatted sql

--changeset dashboard:007-collection-requests
-- Azure DevOps requests a source made, including retries. NULL means not counted: the run is
-- from before this column existed. A source that made none has a real 0.
ALTER TABLE collection_run_sources ADD COLUMN requests integer;
