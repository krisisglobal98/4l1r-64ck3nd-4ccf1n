# ALIR Accounting service

Backend of the Akunting & Finance module of ALIR (`../ALIR`): the books of each legal entity, journals and the posting
engine, periods and closing, reports, and the accounting events of the modules (Accounting & Finance concept v3,
technical spec v1: Phase 0 + 1 + 1B). Go 1.25, PostgreSQL, standard library HTTP.

| Service | For |
|---|---|
| Authentication (`../ALIR_AUTH_SERVICE`) | who calls (JWKS, tenant `tid`, grants `acct.*`, unit scope `ou`); this service's own token (`acct`, secret `ACCT_SERVICE_SECRET`) |
| Portal Master (`../ALIR_PM_SERVICE`) | Bagan Akun, Badan Hukum, Dimensi, Nilai Dimensi, Unit Organisasi, Penentuan Akun, Jenis Pajak, Rekening Bank, Kode Biaya, Format Penomoran, System Parameter — read with this service's token |
| Freight Forwarding (`../ALIR_FF_SERVICE`) | sends accounting events (`POST /acct/events`, its token `ff`); answers its completeness summary |

```bash
cp .env.example .env          # DATABASE_URL (alir_acct_app), MIGRATE_DATABASE_URL (owner), ACCT_APP_PASSWORD, ACCT_SERVICE_SECRET
createdb alir_acct_db && createdb alir_acct_db_test
make db-roles && make migrate-up
make run                      # :8115
make test && make test-e2e    # e2e on 8116 with a fake Portal Master/Authentication/Freight Forwarding on 8117
```

## Rules the engine keeps

| Rule | How |
|---|---|
| Debit = credit | checked per journal when building lines, and by the database trigger when a journal becomes posted |
| Posted journals never change | trigger: no UPDATE/DELETE of a posted journal or its lines; corrections are reversal journals |
| Every journal has a source | manual (maker), recurring (template), opening, closing, reversal (its original), auto (module, document, link, event) |
| Nothing twice, nothing lost | event key `(tenant, source, docType, docId, revision, action)`; one document at a time (advisory lock); failures stay in the queue (`status=exception`) and are retried; daily completeness check against the module's summary |
| Maker ≠ checker (K13) | the maker or submitter never approves; the maker never posts; also with full access |
| Control accounts | receivable/payable/asset/inventory/bank accounts take only module events, opening balances and reversals |
| Dimensions | per account required/forbidden; hierarchy completed (a block names its division and estate); used by the legal entity |
| Periods (K10) | per area `source` (modules) and `gl`: future → open → soft_closed (source, after `ACCT_SOFT_CLOSE_DAYS` working days) → closed; reopen with a reason for `ACCT_REOPEN_HOURS`; period 0 opening balances, 13 audit adjustments; closing period 13 posts the year-end closing journal to retained earnings (role RETAINED_EARNINGS), reopening reverses it |
| Cut-off | a company's own document dated in a closed period waits; an external one (`external: true`, a vendor's bill) goes to the first open period, marked late |
| Kas & Bank (Phase 2) | cash documents are journals of kind `cash` (rights acct.cash); the bank line comes from the Rekening Bank Perusahaan (one Kas & Bank account per account); the other side takes no control account; a cash box never goes below zero; a bank account whose statements are imported must be reconciled before its period closes (checklist) |
| Numbers | Format Penomoran `ACCT.JV/JA/RV/OB/CL` (`{PT}` = the legal entity's Singkatan), counter per legal entity here; defaults when none is set |

## API (`/acct`)

| Method & path | Menu | |
|---|---|---|
| `GET/POST /acct/books` | acct.period update (open) | open a legal entity's books (start date: day 1 of a month); Portal Master marks the entity `books_open` |
| `GET /acct/periods?book=&year=`, `GET /acct/periods/{id}/checklist`, `POST /acct/periods/{id}/{source\|gl}/{soft-close\|close\|reopen}` | acct.period (reopen: approve) | periods with effective status; closing checklist |
| `GET/POST /acct/journals`, `GET/PUT/DELETE /acct/journals/{id}`, `POST /acct/journals/{id}/{submit\|approve\|reject\|post\|reverse}` | acct.journal | manual journals; lines `{account, debit\|credit, currency, rate, dims{ALIAS: code}, partner, reference, description}` |
| `GET/POST /acct/recurring`, `PUT /acct/recurring/{id}`, `POST /acct/recurring/run` | acct.journal / acct.period | recurring templates (accruals reverse on the 1st of the next month) |
| `GET /acct/opening-balance/template.xlsx?book=`, `POST /acct/opening-balance/upload?book=[&commit=true]` | acct.openingBalance | opening balances from Excel (posting needs acct.openingBalance post) |
| `POST /acct/events` | acct.event (service) | accounting event contract v1 (below); 200 posted/skipped, 202 queued, 422 malformed |
| `GET /acct/events?status=exception`, `POST /acct/events/{id}/retry`, `GET /acct/completeness?source=ff&from=&to=` | acct.exception | integration queue and completeness |
| `GET /acct/reports/{trial-balance\|ledger\|balance-sheet\|profit-loss}?book=&from=&to=&account=&dim.ALIAS=&format=xlsx` | acct.report | reports with drill-down and Excel |
| `GET /acct/audit`, `GET /acct/home` | acct.audit / any | audit trail; the caller's queues |
| `POST /acct/cash`, `PUT /acct/cash/{id}` (list/view/actions/reverse: the journal routes, `?cashKind=in\|out\|transfer&cashAccount=`) | acct.cash | Kas Masuk / Kas Keluar `{book, kind, account, accountingDate, description, party, reference, rate, lines[{account, amount, dims, partner, description}]}`; Transfer `{…, toAccount, amount, toAmount, toRate, fee}`; numbers `ACCT.CR/CP/CT` |
| `GET /acct/cash/positions?book=` | acct.cash / reconciliation / report | per bank account and cash box: book balance, last bank balance, open rows, ceiling warning |
| `POST /acct/statements/upload?book=&account=&profile=&fileName=[&commit=true]`, `GET /acct/statements[?account=]`, `GET/DELETE /acct/statements/{id}` | acct.bankStatement | statement file (csv/xlsx/MT940) read with the Profil Mutasi Bank; same file refused, imported rows skipped; saving auto-matches |
| `GET /acct/reconciliation?book=&account=&period=YYYY-MM`, `POST /acct/reconciliation/{auto-match\|match}`, `DELETE /acct/reconciliation/match/{id}`, `POST /acct/statement-lines/{id}/{ignore\|restore}`, `POST /acct/reconciliation/{close\|reopen}` | acct.reconciliation (close/reopen: approve) | bank vs book, open items both sides, matches; closing needs the statement to the period's end and no difference, and freezes the period's matches |

### Accounting event contract v1

```json
{"source": "ff", "docType": "invoice", "docId": "…", "docNo": "INV/0011/12/26", "revision": 1, "action": "post",
 "legalEntity": "", "accountingDate": "2026-12-09", "external": false, "currency": "USD", "rate": "16250",
 "partner": "MMB1141", "link": "/freight-forwarding/invoice/…", "dims": {"CC": "MUO012"},
 "lines": [{"role": "RECEIVABLE", "side": "D", "amount": "1011.00"},
           {"role": "REVENUE", "side": "C", "amount": "1000.00", "hint": {"chargeCode": "MKB001"}},
           {"role": "OUTPUT_VAT", "side": "C", "amount": "11.00", "hint": {"taxType": "MPJ001"}}]}
```

Account of a role: the most specific Penentuan Akun rule (module, document type, legal entity, currency, charge group),
then the master's default (Kode Biaya revenue/cost, Jenis Pajak PPN/PPh, Rekening Bank GL), then a rule naming only the
role. `action: reverse` reverses the journal of the document's revision. Events dated before the book start are skipped.
