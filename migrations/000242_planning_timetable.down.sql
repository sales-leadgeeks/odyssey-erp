DROP INDEX mrp_exceptions_recommendation;
ALTER TABLE mrp_planning_runs DROP COLUMN new_findings, DROP COLUMN new_orders, DROP COLUMN scheduled_for;
DROP TABLE mrp_planning_timetables;
