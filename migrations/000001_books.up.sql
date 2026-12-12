-- Accounting service, Phase 0 + 1 + 1B (Accounting & Finance concept v3, technical spec v1): the books of each legal
-- entity, their periods per area, journals and their lines (immutable once posted), dimension sets, balances, the
-- inbox of accounting events from the modules, recurring journals, the completeness check and the audit trail.
-- Masters (accounts, legal entities, dimensions, account determination) live in Portal Master: a journal line keeps
-- the master's id and a copy of what it showed, so a posted journal reads the same later. Every table belongs to a
-- tenant (RLS); amounts are numeric, never floating point; instants UTC, business dates YYYY-MM-DD.

CREATE SCHEMA acct;

CREATE FUNCTION acct.uuid_v7() RETURNS uuid
    LANGUAGE plpgsql VOLATILE AS
$$
DECLARE
    u  bytea := uuid_send(gen_random_uuid());
    ms bytea := substring(int8send(floor(extract(epoch FROM clock_timestamp()) * 1000)::bigint) FROM 3);
BEGIN
    u := overlay(u PLACING ms FROM 1 FOR 6);
    u := set_byte(u, 6, (get_byte(u, 6) & 15) | 112); -- version 7; the variant bits stay those of v4
    RETURN encode(u, 'hex')::uuid;
END
$$;

CREATE FUNCTION acct.tenant() RETURNS uuid LANGUAGE sql STABLE AS
$$ SELECT (nullif(current_setting('app.tenant_id', true), ''))::uuid $$;

-- Domain events, written in the transaction of the change (transactional outbox).
CREATE TABLE acct.outbox (
    id             uuid         NOT NULL DEFAULT acct.uuid_v7(),
    tenant_id      uuid         NOT NULL DEFAULT acct.tenant(),
    aggregate_type varchar(50)  NOT NULL,
    aggregate_id   uuid         NOT NULL,
    aggregate_code varchar(40)  NULL,
    event_type     varchar(100) NOT NULL,
    payload        jsonb        NOT NULL,
    actor_id       uuid         NOT NULL,
    request_id     varchar(64)  NULL,
    occurred_at    timestamptz  NOT NULL DEFAULT now(),
    published_at   timestamptz  NULL,
    CONSTRAINT outbox_pkey PRIMARY KEY (id)
);
CREATE INDEX outbox_unpublished ON acct.outbox (occurred_at) WHERE published_at IS NULL;

-- Display names of the people who wrote (records name them).
CREATE TABLE acct.actor (
    tenant_id   uuid          NOT NULL DEFAULT acct.tenant(),
    user_id     uuid          NOT NULL,
    name        varchar(150)  NOT NULL,
    updated_at  timestamptz   NOT NULL DEFAULT now(),
    CONSTRAINT actor_pkey PRIMARY KEY (tenant_id, user_id)
);

-- Counters of the document numbers (patterns from Portal Master Format Penomoran).
CREATE TABLE acct.doc_counter (
    tenant_id   uuid         NOT NULL DEFAULT acct.tenant(),
    doc_type    varchar(40)  NOT NULL,
    period      varchar(40)  NOT NULL,           -- reset period, then @ the legal entity for patterns counted per company
    last_number integer      NOT NULL,
    CONSTRAINT doc_counter_pkey PRIMARY KEY (tenant_id, doc_type, period)
);

-- A legal entity's books (Badan Hukum in Portal Master): opened once, from its book start date.
CREATE TABLE acct.book (
    id                      uuid         NOT NULL DEFAULT acct.uuid_v7(),
    tenant_id               uuid         NOT NULL DEFAULT acct.tenant(),
    legal_entity_id         uuid         NOT NULL,
    legal_entity_code       varchar(40)  NOT NULL,
    abbreviation            varchar(10)  NOT NULL,
    name                    varchar(150) NOT NULL,
    org_unit_id             uuid         NOT NULL,      -- the company unit: the users' unit scope covers the books
    org_unit_code           varchar(40)  NOT NULL,
    scope_codes             text[]       NOT NULL DEFAULT '{}',  -- the company unit and the units above it (group, region, …)
    currency                char(3)      NOT NULL,      -- functional currency (ISO)
    fiscal_year_start_month smallint     NOT NULL,
    book_start_date         date         NOT NULL,
    reporting_standard      varchar(16)  NOT NULL,
    is_active               boolean      NOT NULL DEFAULT true,
    created_at              timestamptz  NOT NULL DEFAULT now(),
    created_by              uuid         NOT NULL,
    updated_at              timestamptz  NULL,
    updated_by              uuid         NULL,
    version                 integer      NOT NULL DEFAULT 1,
    CONSTRAINT book_pkey PRIMARY KEY (id),
    CONSTRAINT book_month_check CHECK (fiscal_year_start_month BETWEEN 1 AND 12),
    CONSTRAINT book_currency_check CHECK (currency ~ '^[A-Z]{3}$')
);
CREATE UNIQUE INDEX book_entity ON acct.book (tenant_id, legal_entity_id);
CREATE UNIQUE INDEX book_code ON acct.book (tenant_id, lower(legal_entity_code));

-- Periods of a book: 0 = opening balances (the day before the start), 1–12 the months of a fiscal year, 13 the audit
-- adjustments after the year's last month (dated its last day).
CREATE TABLE acct.period (
    id          uuid        NOT NULL DEFAULT acct.uuid_v7(),
    tenant_id   uuid        NOT NULL DEFAULT acct.tenant(),
    book_id     uuid        NOT NULL REFERENCES acct.book (id),
    fiscal_year integer     NOT NULL,           -- the calendar year the fiscal year starts in
    period_no   smallint    NOT NULL,
    start_date  date        NOT NULL,
    end_date    date        NOT NULL,
    CONSTRAINT period_pkey PRIMARY KEY (id),
    CONSTRAINT period_no_check CHECK (period_no BETWEEN 0 AND 13),
    CONSTRAINT period_dates_check CHECK (end_date >= start_date)
);
CREATE UNIQUE INDEX period_book_no ON acct.period (book_id, fiscal_year, period_no);
CREATE INDEX idx_period_dates ON acct.period (book_id, start_date, end_date);

-- Status of a period per area (K10): source (the modules' documents) and gl (journals of accounting); later ar, ap,
-- cash, asset. future → open → soft_closed → closed; a closed area reopened stays open until reopen_until.
CREATE TABLE acct.period_area (
    tenant_id     uuid         NOT NULL DEFAULT acct.tenant(),
    period_id     uuid         NOT NULL REFERENCES acct.period (id),
    area          varchar(10)  NOT NULL,
    status        varchar(12)  NOT NULL,
    reopen_until  timestamptz  NULL,
    reopen_reason varchar(500) NULL,
    changed_at    timestamptz  NULL,
    changed_by    uuid         NULL,
    CONSTRAINT period_area_pkey PRIMARY KEY (period_id, area),
    CONSTRAINT period_area_area_check CHECK (area IN ('source', 'gl')),
    CONSTRAINT period_area_status_check CHECK (status IN ('future', 'open', 'soft_closed', 'closed'))
);

-- A combination of dimension values carried by journal lines ("dimension set"): reports cut by any dimension.
CREATE TABLE acct.dim_set (
    id          uuid         NOT NULL DEFAULT acct.uuid_v7(),
    tenant_id   uuid         NOT NULL DEFAULT acct.tenant(),
    set_key     text         NOT NULL,          -- canonical: ALIAS=value id;… sorted by alias ('' = no dimension)
    dims        jsonb        NOT NULL,          -- {"CC": {"id": …, "code": …, "name": …}, …}
    CONSTRAINT dim_set_pkey PRIMARY KEY (id)
);
CREATE UNIQUE INDEX dim_set_key ON acct.dim_set (tenant_id, set_key);
CREATE INDEX idx_dim_set_dims ON acct.dim_set USING gin (dims);

-- Recurring journals: a template posted every month on a day (draft or posted as the template says).
CREATE TABLE acct.recurring (
    id           uuid         NOT NULL DEFAULT acct.uuid_v7(),
    tenant_id    uuid         NOT NULL DEFAULT acct.tenant(),
    book_id      uuid         NOT NULL REFERENCES acct.book (id),
    name         varchar(150) NOT NULL,
    description  varchar(500) NULL,
    day_of_month smallint     NOT NULL,         -- 1–28, or 31 = the month's last day
    start_date   date         NOT NULL,
    end_date     date         NULL,
    next_run     date         NULL,
    auto_reverse boolean      NOT NULL DEFAULT false,  -- an accrual: reversed on the first day of the next month
    lines        jsonb        NOT NULL,
    is_active    boolean      NOT NULL DEFAULT true,
    created_at   timestamptz  NOT NULL DEFAULT now(),
    created_by   uuid         NOT NULL,
    updated_at   timestamptz  NULL,
    updated_by   uuid         NULL,
    version      integer      NOT NULL DEFAULT 1,
    CONSTRAINT recurring_pkey PRIMARY KEY (id),
    CONSTRAINT recurring_day_check CHECK (day_of_month BETWEEN 1 AND 28 OR day_of_month = 31)
);

-- Journals. A posted journal never changes (trigger below); a correction is a reversal journal plus a new one.
CREATE TABLE acct.journal (
    id               uuid          NOT NULL DEFAULT acct.uuid_v7(),
    tenant_id        uuid          NOT NULL DEFAULT acct.tenant(),
    book_id          uuid          NOT NULL REFERENCES acct.book (id),
    period_id        uuid          NOT NULL REFERENCES acct.period (id),
    number           varchar(40)   NULL,          -- given when posted (manual) or saved (others)
    kind             varchar(10)   NOT NULL,      -- manual | auto | opening | closing | reversal | recurring
    status           varchar(10)   NOT NULL,      -- draft | submitted | approved | posted | rejected
    accounting_date  date          NOT NULL,
    document_date    date          NOT NULL,
    late             boolean       NOT NULL DEFAULT false,  -- posted in a later period than its document date
    description      varchar(500)  NOT NULL,
    total            numeric(20,2) NOT NULL DEFAULT 0,      -- Σ debit in the functional currency
    source_module    varchar(40)   NULL,
    source_doc_type  varchar(40)   NULL,
    source_doc_id    varchar(64)   NULL,
    source_doc_no    varchar(60)   NULL,
    source_link      varchar(300)  NULL,
    event_id         uuid          NULL,
    reverses_id      uuid          NULL REFERENCES acct.journal (id),
    reversed_by_id   uuid          NULL REFERENCES acct.journal (id),
    auto_reverse_on  date          NULL,
    recurring_id     uuid          NULL REFERENCES acct.recurring (id),
    remark           varchar(500)  NULL,          -- rejection or reversal reason
    created_at       timestamptz   NOT NULL DEFAULT now(),
    created_by       uuid          NOT NULL,
    updated_at       timestamptz   NULL,
    updated_by       uuid          NULL,
    submitted_at     timestamptz   NULL,
    submitted_by     uuid          NULL,
    approved_at      timestamptz   NULL,
    approved_by      uuid          NULL,
    posted_at        timestamptz   NULL,
    posted_by        uuid          NULL,
    version          integer       NOT NULL DEFAULT 1,
    CONSTRAINT journal_pkey PRIMARY KEY (id),
    CONSTRAINT journal_kind_check CHECK (kind IN ('manual', 'auto', 'opening', 'closing', 'reversal', 'recurring')),
    CONSTRAINT journal_status_check CHECK (status IN ('draft', 'submitted', 'approved', 'posted', 'rejected')),
    CONSTRAINT journal_posted_check CHECK ((status = 'posted') = (posted_at IS NOT NULL AND number IS NOT NULL))
);
CREATE UNIQUE INDEX journal_number ON acct.journal (tenant_id, book_id, number) WHERE number IS NOT NULL;
CREATE UNIQUE INDEX journal_reversal_once ON acct.journal (reverses_id) WHERE reverses_id IS NOT NULL;
CREATE INDEX idx_journal_book_date ON acct.journal (book_id, accounting_date);
CREATE INDEX idx_journal_period ON acct.journal (period_id, status);
CREATE INDEX idx_journal_source ON acct.journal (tenant_id, source_module, source_doc_id);
CREATE INDEX idx_journal_status ON acct.journal (tenant_id, status);

CREATE TABLE acct.journal_line (
    id              uuid          NOT NULL DEFAULT acct.uuid_v7(),
    tenant_id       uuid          NOT NULL DEFAULT acct.tenant(),
    journal_id      uuid          NOT NULL REFERENCES acct.journal (id) ON DELETE CASCADE,
    line_no         smallint      NOT NULL,
    account_id      uuid          NOT NULL,
    account_code    varchar(40)   NOT NULL,
    account_no      varchar(30)   NOT NULL,
    account_name    varchar(150)  NOT NULL,
    account_type    varchar(30)   NOT NULL,
    debit           numeric(20,2) NOT NULL DEFAULT 0,
    credit          numeric(20,2) NOT NULL DEFAULT 0,
    currency        char(3)       NOT NULL,       -- transaction currency
    amount_tx       numeric(20,2) NOT NULL,       -- in the transaction currency (positive)
    rate            numeric(20,8) NOT NULL DEFAULT 1,
    dim_set_id      uuid          NOT NULL REFERENCES acct.dim_set (id),
    partner_code    varchar(40)   NULL,
    tax_registration_code varchar(40) NULL,
    account_role    varchar(30)   NULL,
    reference       varchar(100)  NULL,
    description     varchar(500)  NULL,
    CONSTRAINT journal_line_pkey PRIMARY KEY (id),
    CONSTRAINT journal_line_side_check CHECK ((debit > 0 AND credit = 0) OR (credit > 0 AND debit = 0)),
    CONSTRAINT journal_line_amount_check CHECK (amount_tx > 0 AND rate > 0)
);
CREATE UNIQUE INDEX journal_line_no ON acct.journal_line (journal_id, line_no);
CREATE INDEX idx_journal_line_account ON acct.journal_line (tenant_id, account_id);

-- Balances per book, period, account, dimension set and transaction currency; written with each posting.
CREATE TABLE acct.balance (
    tenant_id   uuid          NOT NULL DEFAULT acct.tenant(),
    book_id     uuid          NOT NULL REFERENCES acct.book (id),
    period_id   uuid          NOT NULL REFERENCES acct.period (id),
    account_id  uuid          NOT NULL,
    dim_set_id  uuid          NOT NULL REFERENCES acct.dim_set (id),
    currency    char(3)       NOT NULL,
    debit       numeric(20,2) NOT NULL DEFAULT 0,
    credit      numeric(20,2) NOT NULL DEFAULT 0,
    debit_tx    numeric(20,2) NOT NULL DEFAULT 0,
    credit_tx   numeric(20,2) NOT NULL DEFAULT 0,
    CONSTRAINT balance_pkey PRIMARY KEY (book_id, period_id, account_id, dim_set_id, currency)
);
CREATE INDEX idx_balance_account ON acct.balance (book_id, account_id);

-- Accounting events from the modules (contract v1): one row per idempotency key, whatever happened to it.
CREATE TABLE acct.event (
    id              uuid          NOT NULL DEFAULT acct.uuid_v7(),
    tenant_id       uuid          NOT NULL DEFAULT acct.tenant(),
    source          varchar(40)   NOT NULL,
    doc_type        varchar(40)   NOT NULL,
    doc_id          varchar(64)   NOT NULL,
    doc_no          varchar(60)   NULL,
    revision        integer       NOT NULL,
    action          varchar(8)    NOT NULL,       -- post | reverse
    accounting_date date          NOT NULL,
    legal_entity    varchar(40)   NULL,
    total           numeric(20,2) NOT NULL DEFAULT 0,   -- Σ debit in the document currency (completeness)
    payload         jsonb         NOT NULL,
    status          varchar(10)   NOT NULL,       -- posted | skipped | exception
    reason          varchar(1000) NULL,
    journal_id      uuid          NULL REFERENCES acct.journal (id),
    attempts        integer       NOT NULL DEFAULT 1,
    received_at     timestamptz   NOT NULL DEFAULT now(),
    processed_at    timestamptz   NULL,
    received_by     uuid          NOT NULL,
    CONSTRAINT event_pkey PRIMARY KEY (id),
    CONSTRAINT event_action_check CHECK (action IN ('post', 'reverse')),
    CONSTRAINT event_status_check CHECK (status IN ('posted', 'skipped', 'exception'))
);
CREATE UNIQUE INDEX event_key ON acct.event (tenant_id, source, doc_type, doc_id, revision, action);
CREATE INDEX idx_event_status ON acct.event (tenant_id, status, received_at);
CREATE INDEX idx_event_doc ON acct.event (tenant_id, source, doc_id);
CREATE INDEX idx_event_day ON acct.event (tenant_id, source, accounting_date);

-- Completeness check: what a module says it made final on a day against what reached the books.
CREATE TABLE acct.completeness (
    tenant_id     uuid          NOT NULL DEFAULT acct.tenant(),
    source        varchar(40)   NOT NULL,
    day           date          NOT NULL,
    doc_type      varchar(40)   NOT NULL,
    source_count  integer       NOT NULL,
    source_total  numeric(20,2) NOT NULL,
    acct_count    integer       NOT NULL,
    acct_total    numeric(20,2) NOT NULL,
    checked_at    timestamptz   NOT NULL DEFAULT now(),
    CONSTRAINT completeness_pkey PRIMARY KEY (tenant_id, source, day, doc_type)
);

-- Audit trail of what accounting people did (postings, reversals, periods, queue): who, when, what.
CREATE TABLE acct.audit (
    id          uuid          NOT NULL DEFAULT acct.uuid_v7(),
    tenant_id   uuid          NOT NULL DEFAULT acct.tenant(),
    at          timestamptz   NOT NULL DEFAULT now(),
    actor_id    uuid          NOT NULL,
    action      varchar(40)   NOT NULL,
    entity      varchar(20)   NOT NULL,       -- journal | period | event | book | recurring | opening
    entity_id   uuid          NULL,
    book_id     uuid          NULL,
    summary     varchar(500)  NOT NULL,
    detail      jsonb         NULL,
    CONSTRAINT audit_pkey PRIMARY KEY (id)
);
CREATE INDEX idx_audit_at ON acct.audit (tenant_id, at DESC);
CREATE INDEX idx_audit_entity ON acct.audit (entity_id);

-- A posted journal and its lines never change: only the link to the journal that reversed it may be set, once.
CREATE FUNCTION acct.journal_guard() RETURNS trigger LANGUAGE plpgsql AS
$$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF OLD.status = 'posted' THEN
            RAISE EXCEPTION 'posted journal % cannot be deleted', OLD.number USING ERRCODE = 'P0001';
        END IF;
        RETURN OLD;
    END IF;
    IF OLD.status = 'posted' THEN
        IF NEW.reversed_by_id IS DISTINCT FROM OLD.reversed_by_id AND OLD.reversed_by_id IS NULL
           AND (NEW.status, NEW.number, NEW.total, NEW.accounting_date, NEW.period_id, NEW.book_id, NEW.description, NEW.kind)
               IS NOT DISTINCT FROM (OLD.status, OLD.number, OLD.total, OLD.accounting_date, OLD.period_id, OLD.book_id, OLD.description, OLD.kind) THEN
            RETURN NEW;
        END IF;
        RAISE EXCEPTION 'posted journal % cannot be changed', OLD.number USING ERRCODE = 'P0001';
    END IF;
    -- Becoming posted: debit equals credit, and there are at least two lines.
    IF NEW.status = 'posted' THEN
        PERFORM 1 FROM acct.journal_line l WHERE l.journal_id = NEW.id
            HAVING count(*) >= 2 AND sum(l.debit) = sum(l.credit) AND sum(l.debit) = NEW.total;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'journal % is not balanced', NEW.id USING ERRCODE = 'P0002';
        END IF;
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER journal_guard BEFORE UPDATE OR DELETE ON acct.journal FOR EACH ROW EXECUTE FUNCTION acct.journal_guard();

CREATE FUNCTION acct.journal_line_guard() RETURNS trigger LANGUAGE plpgsql AS
$$
DECLARE st varchar(10);
BEGIN
    SELECT status INTO st FROM acct.journal WHERE id = coalesce(NEW.journal_id, OLD.journal_id);
    IF st = 'posted' THEN
        RAISE EXCEPTION 'lines of a posted journal cannot change' USING ERRCODE = 'P0001';
    END IF;
    RETURN coalesce(NEW, OLD);
END
$$;
CREATE TRIGGER journal_line_guard BEFORE INSERT OR UPDATE OR DELETE ON acct.journal_line FOR EACH ROW EXECUTE FUNCTION acct.journal_line_guard();

-- Row-Level Security on every table.
DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['outbox', 'actor', 'doc_counter', 'book', 'period', 'period_area', 'dim_set', 'recurring', 'journal',
        'journal_line', 'balance', 'event', 'completeness', 'audit'] LOOP
        EXECUTE format('ALTER TABLE acct.%I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('CREATE POLICY tenant_isolation ON acct.%I USING (tenant_id = acct.tenant()) WITH CHECK (tenant_id = acct.tenant())', t);
    END LOOP;
END $$;

-- Background work runs per tenant: the tenants that have books (security definer: reads across tenants, ids only).
CREATE FUNCTION acct.book_tenants() RETURNS SETOF uuid LANGUAGE sql STABLE SECURITY DEFINER SET search_path = acct, pg_temp AS
$$ SELECT DISTINCT tenant_id FROM acct.book WHERE is_active $$;
