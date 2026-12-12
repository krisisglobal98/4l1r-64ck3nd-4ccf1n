-- Data access of the application role on this database (make migrate-up runs it after the migrations).
DO $$ BEGIN EXECUTE format('GRANT CONNECT ON DATABASE %I TO alir_acct_app', current_database()); END $$;
GRANT USAGE ON SCHEMA acct TO alir_acct_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA acct TO alir_acct_app;
GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA acct TO alir_acct_app;
