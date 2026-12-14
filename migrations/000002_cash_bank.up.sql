-- Phase 2 Kas & Bank (Accounting spec section 12).
--   journal (kind cash)   Kas Masuk / Kas Keluar / Transfer: a journal with a cash header (the bank account or cash box,
--                         the other account of a transfer, payer/payee, reference); its bank lines come from the account
--   statement, statement_line   a bank statement file read with a Profil Mutasi Bank, and its rows
--   recon_match, recon_match_line   a statement row (or rows) matched with the posted journal lines of the account
--   recon_period          a bank account's reconciliation of one period, closed by an approver

ALTER TABLE acct.journal DROP CONSTRAINT journal_kind_check;
ALTER TABLE acct.journal
    ADD CONSTRAINT journal_kind_check CHECK (kind IN ('manual', 'auto', 'opening', 'closing', 'reversal', 'recurring', 'cash')),
    ADD COLUMN cash_kind       varchar(10)  NULL,   -- in | out | transfer (also kept on the reversal of a cash document)
    ADD COLUMN cash_account    varchar(40)  NULL,   -- Rekening Bank Perusahaan code (transfer: from)
    ADD COLUMN cash_account_to varchar(40)  NULL,   -- transfer: to
    ADD COLUMN cash_party      varchar(150) NULL,   -- received from / paid to
    ADD COLUMN cash_reference  varchar(100) NULL,   -- cheque, giro, transfer or bank reference
    ADD CONSTRAINT journal_cash_check CHECK ((cash_kind IS NULL) = (cash_account IS NULL)
        AND (cash_kind IS NULL OR cash_kind IN ('in', 'out', 'transfer'))
        AND ((cash_kind = 'transfer') = (cash_account_to IS NOT NULL))
        AND (kind <> 'cash' OR cash_kind IS NOT NULL));
CREATE INDEX idx_journal_cash ON acct.journal (tenant_id, cash_kind, cash_account) WHERE cash_kind IS NOT NULL;

CREATE TABLE acct.statement (
    id              uuid          NOT NULL DEFAULT acct.uuid_v7(),
    tenant_id       uuid          NOT NULL DEFAULT acct.tenant(),
    book_id         uuid          NOT NULL REFERENCES acct.book (id),
    bank_account    varchar(40)   NOT NULL,       -- Rekening Bank Perusahaan code
    gl_account_id   uuid          NOT NULL,       -- its Kas & Bank account at import
    currency        char(3)       NOT NULL,
    profile_code    varchar(40)   NOT NULL,
    file_name       varchar(200)  NOT NULL,
    file_sha256     char(64)      NOT NULL,
    date_from       date          NOT NULL,
    date_to         date          NOT NULL,
    opening_balance numeric(20,2) NULL,
    closing_balance numeric(20,2) NULL,
    total_debit     numeric(20,2) NOT NULL DEFAULT 0,  -- money out
    total_credit    numeric(20,2) NOT NULL DEFAULT 0,  -- money in
    line_count      integer       NOT NULL DEFAULT 0,
    warnings        text[]        NOT NULL DEFAULT '{}',
    created_at      timestamptz   NOT NULL DEFAULT now(),
    created_by      uuid          NOT NULL,
    CONSTRAINT statement_pkey PRIMARY KEY (id),
    CONSTRAINT statement_dates_check CHECK (date_to >= date_from)
);
CREATE UNIQUE INDEX statement_file_once ON acct.statement (tenant_id, bank_account, file_sha256);
CREATE INDEX idx_statement_account ON acct.statement (tenant_id, bank_account, date_to DESC);

CREATE TABLE acct.recon_match (
    id            uuid          NOT NULL DEFAULT acct.uuid_v7(),
    tenant_id     uuid          NOT NULL DEFAULT acct.tenant(),
    book_id       uuid          NOT NULL REFERENCES acct.book (id),
    bank_account  varchar(40)   NOT NULL,
    kind          varchar(8)    NOT NULL,   -- auto | manual
    rule          varchar(40)   NULL,       -- the auto rule that matched (reference | amount_date)
    amount        numeric(20,2) NOT NULL,   -- signed: + money in
    created_at    timestamptz   NOT NULL DEFAULT now(),
    created_by    uuid          NOT NULL,
    CONSTRAINT recon_match_pkey PRIMARY KEY (id),
    CONSTRAINT recon_match_kind_check CHECK (kind IN ('auto', 'manual'))
);
CREATE INDEX idx_recon_match_account ON acct.recon_match (tenant_id, bank_account);

CREATE TABLE acct.statement_line (
    id             uuid          NOT NULL DEFAULT acct.uuid_v7(),
    tenant_id      uuid          NOT NULL DEFAULT acct.tenant(),
    statement_id   uuid          NOT NULL REFERENCES acct.statement (id) ON DELETE CASCADE,
    bank_account   varchar(40)   NOT NULL,
    line_no        integer       NOT NULL,
    tx_date        date          NOT NULL,
    description    varchar(500)  NOT NULL,
    reference      varchar(100)  NULL,
    debit          numeric(20,2) NOT NULL DEFAULT 0,  -- money out of the account
    credit         numeric(20,2) NOT NULL DEFAULT 0,  -- money in
    balance        numeric(20,2) NULL,
    dedup_key      varchar(200)  NOT NULL,            -- account + date + amount + description + balance (decision P5)
    status         varchar(8)    NOT NULL DEFAULT 'open',  -- open | matched | ignored
    ignore_reason  varchar(300)  NULL,
    match_id       uuid          NULL REFERENCES acct.recon_match (id) ON DELETE SET NULL,
    CONSTRAINT statement_line_pkey PRIMARY KEY (id),
    CONSTRAINT statement_line_side_check CHECK ((debit > 0 AND credit = 0) OR (credit > 0 AND debit = 0)),
    CONSTRAINT statement_line_status_check CHECK (status IN ('open', 'matched', 'ignored') AND ((status = 'matched') = (match_id IS NOT NULL)))
);
CREATE UNIQUE INDEX statement_line_once ON acct.statement_line (tenant_id, bank_account, dedup_key);
CREATE INDEX idx_statement_line_open ON acct.statement_line (tenant_id, bank_account, status, tx_date);
CREATE INDEX idx_statement_line_match ON acct.statement_line (match_id);

-- The journal lines of a match: a posted line is in one match at most.
CREATE TABLE acct.recon_match_line (
    tenant_id        uuid NOT NULL DEFAULT acct.tenant(),
    match_id         uuid NOT NULL REFERENCES acct.recon_match (id) ON DELETE CASCADE,
    journal_line_id  uuid NOT NULL REFERENCES acct.journal_line (id),
    CONSTRAINT recon_match_line_pkey PRIMARY KEY (journal_line_id)
);
CREATE INDEX idx_recon_match_line_match ON acct.recon_match_line (match_id);

CREATE TABLE acct.recon_period (
    id                uuid          NOT NULL DEFAULT acct.uuid_v7(),
    tenant_id         uuid          NOT NULL DEFAULT acct.tenant(),
    book_id           uuid          NOT NULL REFERENCES acct.book (id),
    bank_account      varchar(40)   NOT NULL,
    period_id         uuid          NOT NULL REFERENCES acct.period (id),
    statement_balance numeric(20,2) NOT NULL,
    book_balance      numeric(20,2) NOT NULL,
    open_bank         integer       NOT NULL,   -- statement rows not matched
    open_book         integer       NOT NULL,   -- journal lines not matched
    closed_at         timestamptz   NOT NULL DEFAULT now(),
    closed_by         uuid          NOT NULL,
    note              varchar(500)  NULL,
    CONSTRAINT recon_period_pkey PRIMARY KEY (id)
);
CREATE UNIQUE INDEX recon_period_once ON acct.recon_period (tenant_id, bank_account, period_id);

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['statement', 'statement_line', 'recon_match', 'recon_match_line', 'recon_period'] LOOP
        EXECUTE format('ALTER TABLE acct.%I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('CREATE POLICY tenant_isolation ON acct.%I USING (tenant_id = acct.tenant()) WITH CHECK (tenant_id = acct.tenant())', t);
    END LOOP;
END $$;
