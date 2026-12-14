-- Monitoring role for the All-Seeing agent. Run once as a superuser:
--
--   docker exec -i postgres psql -U postgres < postgres-role.sql
--   docker exec -it postgres psql -U postgres -c '\password allseeing'
--
-- The second command prompts for the password, so it never appears on a
-- command line or in shell history. Put the same password in
-- /etc/allseeing/pg_password on the host.
--
-- pg_monitor lets the role read statistics views (pg_stat_activity,
-- pg_stat_database, database sizes). It gets no access to any table.

CREATE ROLE allseeing WITH LOGIN CONNECTION LIMIT 2;
GRANT pg_monitor TO allseeing;
ALTER ROLE allseeing SET default_transaction_read_only = on;
ALTER ROLE allseeing SET statement_timeout = '5s';
