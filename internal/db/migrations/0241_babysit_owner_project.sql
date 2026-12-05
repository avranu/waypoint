-- WP-2190: the project whose membership a babysit's runner owner must keep:
-- the project of the automation that started it, carried over when it is
-- resumed. 0: any project its repository is attached to.
ALTER TABLE babysits ADD COLUMN owner_project_id INTEGER NOT NULL DEFAULT 0;
