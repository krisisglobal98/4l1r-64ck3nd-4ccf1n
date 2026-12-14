DROP TABLE acct.recon_period;
DROP TABLE acct.recon_match_line;
DROP TABLE acct.statement_line;
DROP TABLE acct.recon_match;
DROP TABLE acct.statement;
DROP INDEX acct.idx_journal_cash;
-- cash journals cannot be removed once posted; refuse to go down while any exist
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM acct.journal WHERE kind = 'cash' OR cash_kind IS NOT NULL) THEN
        RAISE EXCEPTION 'cash journals exist; migration 000002 cannot be rolled back';
    END IF;
END $$;
ALTER TABLE acct.journal DROP CONSTRAINT journal_cash_check, DROP CONSTRAINT journal_kind_check,
    DROP COLUMN cash_reference, DROP COLUMN cash_party, DROP COLUMN cash_account_to, DROP COLUMN cash_account, DROP COLUMN cash_kind;
ALTER TABLE acct.journal ADD CONSTRAINT journal_kind_check CHECK (kind IN ('manual', 'auto', 'opening', 'closing', 'reversal', 'recurring'));
