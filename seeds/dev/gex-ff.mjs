// Development only: Accounting data for a freight forwarding company (default tenant gex), through the APIs so every
// rule and audit applies; safe to run again (what exists is reused). Org tree up to Perusahaan, 70 FF accounts (SAK EP),
// legal entity (book start 2026-12-01, sample), tax type and bank accounts, Penentuan Akun, ACCT_DEFAULT_LEGAL_ENTITY,
// opens the book and reprocesses the queue. Run: ALIR_USER=… ALIR_PASSWORD=… [ALIR_TENANT=gex] node seeds/dev/gex-ff.mjs
import { client, AUTH, PM, ACCT } from './api.mjs'

const USER = process.env.ALIR_USER, PASSWORD = process.env.ALIR_PASSWORD, TENANT = process.env.ALIR_TENANT ?? 'gex'
if (!USER || !PASSWORD) { console.error('Isi ALIR_USER dan ALIR_PASSWORD (admin perusahaan GEX).'); process.exit(1) }
const lr = await fetch(AUTH + '/auth/login', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ username: USER, password: PASSWORD, tenant: TENANT, tenantCode: TENANT }) })
const lb = await lr.json().catch(() => ({}))
if (!lb.token) { console.error('Login gagal:', lr.status, lb.code ?? '', lb.message ?? ''); process.exit(1) }
const c = client(lb.token)
const DUMMY = 'DUMMY dev (Tahap I Akunting 2026-12-14): ganti dengan data resmi.'

const list = (b) => Array.isArray(b) ? b : (b?.items ?? b?.rows ?? b?.data ?? [])
async function must(method, url, body, ok = [200, 201]) {
  const r = await c(method, url, body)
  if (!ok.includes(r.status)) throw new Error(`${method} ${url} → ${r.status} ${JSON.stringify(r.body).slice(0, 400)}`)
  return r.body
}
async function findOrCreate(base, match, body, label) {
  const found = list(await must('GET', PM + base)).find(match)
  if (found) { console.log(`= ${label}: ${found.code}`); return found }
  const x = await must('POST', PM + base, body)
  console.log(`+ ${label}: ${x.code}`)
  return x
}

// 1. Pohon organisasi GEX sampai level Perusahaan
const OU = '/pm/masters/org-units'
const g = await findOrCreate(OU, (u) => u.levelCode === 'group', { name: 'Grup GEX', levelCode: 'group', description: DUMMY }, 'Group')
const rg = await findOrCreate(OU, (u) => u.levelCode === 'region' && u.parentCode === g.code, { name: 'Jakarta', levelCode: 'region', parentCode: g.code, description: DUMMY }, 'Region')
const wl = await findOrCreate(OU, (u) => u.levelCode === 'wilayah' && u.parentCode === rg.code, { name: 'Jakarta Barat', levelCode: 'wilayah', parentCode: rg.code, description: DUMMY }, 'Wilayah')
const co = await findOrCreate(OU, (u) => u.levelCode === 'company' && u.parentCode === wl.code, { name: 'PT. Globalindo Express Cargo', levelCode: 'company', parentCode: wl.code, description: DUMMY }, 'Perusahaan')

// 2. Template COA Freight Forwarding (SAK EP), global
// [no, nama, tipe, {header, allowDetail, parent, control, cf}]
const H = (o = {}) => ({ header: true, ...o })
const A = [
  ['1-1000', 'Kas dan Bank', 'cash_bank', H({ allowDetail: true })],
  ['1-1100', 'Kas Kecil', 'cash_bank', { parent: '1-1000', cf: 'operating' }],
  ['1-1200', 'Bank Rupiah', 'cash_bank', { parent: '1-1000', control: 'bank', cf: 'operating' }],
  ['1-1300', 'Bank Valas (USD)', 'cash_bank', { parent: '1-1000', control: 'bank', cf: 'operating' }],
  ['1-2000', 'Piutang Usaha', 'receivable', H()],
  ['1-2100', 'Piutang Usaha Pelanggan', 'receivable', { parent: '1-2000', control: 'receivable', cf: 'operating' }],
  ['1-2200', 'Piutang Talangan (Reimbursement)', 'receivable', { parent: '1-2000', control: 'receivable', cf: 'operating' }],
  ['1-3000', 'Aset Lancar Lainnya', 'other_current_asset', H({ allowDetail: true })],
  ['1-3100', 'Uang Muka Pemasok', 'other_current_asset', { parent: '1-3000', cf: 'operating' }],
  ['1-3200', 'Biaya Dibayar Dimuka', 'other_current_asset', { parent: '1-3000', cf: 'operating' }],
  ['1-3300', 'PPN Masukan', 'other_current_asset', { parent: '1-3000', cf: 'operating' }],
  ['1-3400', 'PPh Dibayar Dimuka (Dipotong Pelanggan)', 'other_current_asset', { parent: '1-3000', cf: 'operating' }],
  ['1-3500', 'PPh 25 Dibayar Dimuka', 'other_current_asset', { parent: '1-3000', cf: 'operating' }],
  ['1-3600', 'Piutang Lain-lain', 'other_current_asset', { parent: '1-3000', cf: 'operating' }],
  ['1-4000', 'Aset Tetap', 'fixed_asset', H()],
  ['1-4100', 'Kendaraan', 'fixed_asset', { parent: '1-4000', control: 'asset', cf: 'investing' }],
  ['1-4200', 'Peralatan dan Inventaris Kantor', 'fixed_asset', { parent: '1-4000', control: 'asset', cf: 'investing' }],
  ['1-5000', 'Akumulasi Penyusutan', 'accumulated_depreciation', H()],
  ['1-5100', 'Akumulasi Penyusutan Kendaraan', 'accumulated_depreciation', { parent: '1-5000' }],
  ['1-5200', 'Akumulasi Penyusutan Peralatan Kantor', 'accumulated_depreciation', { parent: '1-5000' }],
  ['2-1000', 'Utang Usaha', 'payable', H()],
  ['2-1100', 'Utang Usaha Pemasok', 'payable', { parent: '2-1000', control: 'payable', cf: 'operating' }],
  ['2-2000', 'Liabilitas Jangka Pendek Lainnya', 'other_current_liability', H({ allowDetail: true })],
  ['2-2100', 'Uang Muka / Deposit Pelanggan', 'other_current_liability', { parent: '2-2000', cf: 'operating' }],
  ['2-2200', 'PPN Keluaran', 'other_current_liability', { parent: '2-2000', cf: 'operating' }],
  ['2-2300', 'Utang PPh 23', 'other_current_liability', { parent: '2-2000', cf: 'operating' }],
  ['2-2400', 'Utang PPh 15', 'other_current_liability', { parent: '2-2000', cf: 'operating' }],
  ['2-2500', 'Utang PPh 4 ayat 2', 'other_current_liability', { parent: '2-2000', cf: 'operating' }],
  ['2-2600', 'Utang PPh 21', 'other_current_liability', { parent: '2-2000', cf: 'operating' }],
  ['2-2700', 'Utang Gaji', 'other_current_liability', { parent: '2-2000', cf: 'operating' }],
  ['2-2800', 'Biaya Masih Harus Dibayar', 'other_current_liability', { parent: '2-2000', cf: 'operating' }],
  ['3-1000', 'Ekuitas', 'equity', H()],
  ['3-1100', 'Modal Disetor', 'equity', { parent: '3-1000', cf: 'financing' }],
  ['3-1200', 'Laba Ditahan', 'equity', { parent: '3-1000' }],
  ['3-1300', 'Laba Tahun Berjalan', 'equity', { parent: '3-1000' }],
  ['3-1400', 'Ekuitas Saldo Awal', 'equity', { parent: '3-1000' }],
  ['4-1000', 'Pendapatan Jasa', 'revenue', H({ allowDetail: true })],
  ['4-1100', 'Pendapatan Freight', 'revenue', { parent: '4-1000' }],
  ['4-1200', 'Pendapatan Trucking', 'revenue', { parent: '4-1000' }],
  ['4-1300', 'Pendapatan Kepabeanan', 'revenue', { parent: '4-1000' }],
  ['4-1400', 'Pendapatan Pergudangan', 'revenue', { parent: '4-1000' }],
  ['4-1500', 'Pendapatan Dokumen', 'revenue', { parent: '4-1000' }],
  ['4-1600', 'Pendapatan Jasa Origin dan Destination', 'revenue', { parent: '4-1000' }],
  ['4-1700', 'Pendapatan Asuransi', 'revenue', { parent: '4-1000' }],
  ['4-1800', 'Pendapatan Surcharge', 'revenue', { parent: '4-1000' }],
  ['4-1900', 'Pendapatan Jasa Lainnya', 'revenue', { parent: '4-1000' }],
  ['5-1000', 'Harga Pokok Jasa', 'cogs', H({ allowDetail: true })],
  ['5-1100', 'Harga Pokok Freight', 'cogs', { parent: '5-1000' }],
  ['5-1200', 'Harga Pokok Trucking', 'cogs', { parent: '5-1000' }],
  ['5-1300', 'Harga Pokok Kepabeanan', 'cogs', { parent: '5-1000' }],
  ['5-1400', 'Harga Pokok Pergudangan', 'cogs', { parent: '5-1000' }],
  ['5-1500', 'Harga Pokok Dokumen', 'cogs', { parent: '5-1000' }],
  ['5-1600', 'Harga Pokok Origin dan Destination', 'cogs', { parent: '5-1000' }],
  ['5-1700', 'Harga Pokok Asuransi', 'cogs', { parent: '5-1000' }],
  ['5-1800', 'Harga Pokok Surcharge', 'cogs', { parent: '5-1000' }],
  ['5-1900', 'Harga Pokok Jasa Lainnya', 'cogs', { parent: '5-1000' }],
  ['6-1000', 'Beban Usaha', 'expense', H({ allowDetail: true })],
  ['6-1100', 'Beban Gaji dan Tunjangan', 'expense', { parent: '6-1000' }],
  ['6-1200', 'Beban Sewa', 'expense', { parent: '6-1000' }],
  ['6-1300', 'Beban Listrik, Air, dan Telekomunikasi', 'expense', { parent: '6-1000' }],
  ['6-1400', 'Beban Penyusutan', 'expense', { parent: '6-1000' }],
  ['6-1500', 'Beban Administrasi Bank', 'expense', { parent: '6-1000' }],
  ['6-1900', 'Beban Umum dan Administrasi Lainnya', 'expense', { parent: '6-1000' }],
  ['7-1000', 'Pendapatan Lain-lain', 'other_income', H()],
  ['7-1100', 'Pendapatan Bunga Bank', 'other_income', { parent: '7-1000' }],
  ['7-1200', 'Laba Selisih Kurs', 'other_income', { parent: '7-1000' }],
  ['8-1000', 'Beban Lain-lain', 'other_expense', H()],
  ['8-1100', 'Beban Bunga', 'other_expense', { parent: '8-1000' }],
  ['8-1200', 'Rugi Selisih Kurs', 'other_expense', { parent: '8-1000' }],
  ['8-1300', 'Selisih Pembulatan', 'other_expense', { parent: '8-1000' }],
]
// Template COA global hanya boleh dibuat admin platform: akun dibuat langsung di Bagan Akun GEX (sama isinya).
const ACC = '/pm/masters/accounts'
const mine = Object.fromEntries(list(await must('GET', PM + ACC)).map((a) => [a.accountNo, a.code]))
let added = 0
for (const [no, name, type, o] of A) {
  if (mine[no]) continue
  const x = await must('POST', PM + ACC, { accountNo: no, name, accountType: type, header: !!o.header,
    ...(o.parent && { parentCode: mine[o.parent] }), ...(o.control && { controlKind: o.control }), ...(o.cf && { cashFlowCategory: o.cf }),
    description: 'COA contoh Freight Forwarding (SAK EP). ' + DUMMY })
  mine[no] = x.code
  added++
}
console.log(`  Bagan Akun GEX: ${added} akun ditambah, ${A.length - added} sudah ada`)
const acc = Object.fromEntries(list(await must('GET', PM + '/pm/masters/accounts')).map((a) => [a.accountNo, a.code]))
const ac = (no) => { if (!acc[no]) throw new Error('akun ' + no + ' tidak ada'); return acc[no] }

// 3. Badan Hukum GEX
const prof = list(await must('GET', PM + '/pm/masters/company-profiles'))[0]
const cur = list(await must('GET', PM + '/pm/masters/currencies'))
const idr = cur.find((x) => x.isoCode === 'IDR')?.code ?? 'MMU001'
const LE = '/pm/masters/legal-entities'
const le = await findOrCreate(LE, (x) => x.abbreviation === 'GEX', { name: prof?.name ?? 'PT. GLOBALINDO EXPRESS CARGO', unitCode: co.code, abbreviation: 'GEX',
  npwp: prof?.npwp ?? undefined, currencyCode: idr, fiscalYearStartMonth: 1, reportingStandard: 'sak_ep', bookStartDate: '2026-12-01',
  ...(prof?.code && { profileCode: prof.code }), description: 'NPWP dan tanggal mulai buku 2026-12-01 masih contoh. ' + DUMMY }, 'Badan Hukum')

// 4. Akun di Jenis Pajak
const TX = '/pm/masters/tax-types'
for (const t of list(await must('GET', PM + TX))) {
  let body
  if (t.category === 'PPN') body = { outputVatAccountCode: ac('2-2200'), inputVatAccountCode: ac('1-3300') }
  else if (t.category === 'PPH23') body = { whtPayableAccountCode: ac('2-2300'), whtPrepaidAccountCode: ac('1-3400') }
  else if (t.category === 'PPH15') body = { whtPayableAccountCode: ac('2-2400'), whtPrepaidAccountCode: ac('1-3400') }
  else if (t.category === 'PPH4_2') body = { whtPayableAccountCode: ac('2-2500'), whtPrepaidAccountCode: ac('1-3400') }
  else continue
  await must('PUT', PM + `${TX}/${t.code}`, body)
}
console.log('  Jenis Pajak: akun diisi')

// 5. Akun buku besar rekening bank perusahaan
const BK = '/pm/masters/company-bank-accounts'
for (const b of list(await must('GET', PM + BK))) {
  await must('PUT', PM + `${BK}/${b.code}`, { glAccountCode: ac(b.currencyCode === idr ? '1-1200' : '1-1300') })
}
console.log('  Rekening bank: akun buku besar diisi')

// 6. Penentuan Akun
const AD = '/pm/masters/account-determinations'
const rules = [
  // umum (semua modul)
  ['Piutang usaha', 'RECEIVABLE', '1-2100'], ['Utang usaha', 'PAYABLE', '2-1100'], ['Kas / bank (cadangan)', 'BANK', '1-1200'],
  ['Deposit pelanggan', 'CUSTOMER_DEPOSIT', '2-2100'], ['Uang muka pemasok', 'VENDOR_ADVANCE', '1-3100'],
  ['Laba selisih kurs', 'FX_GAIN', '7-1200'], ['Rugi selisih kurs', 'FX_LOSS', '8-1200'], ['Selisih pembulatan', 'ROUNDING', '8-1300'],
  ['Biaya administrasi bank', 'BANK_FEE', '6-1500'], ['Beban lain penerimaan', 'EXPENSE', '6-1900'],
  ['Laba ditahan', 'RETAINED_EARNINGS', '3-1200'], ['Laba tahun berjalan', 'CURRENT_EARNINGS', '3-1300'], ['Ekuitas saldo awal', 'OPENING_EQUITY', '3-1400'],
  ['Pendapatan lainnya (cadangan)', 'REVENUE', '4-1900'], ['Harga pokok lainnya (cadangan)', 'COST', '5-1900'],
  ['PPN keluaran (cadangan)', 'OUTPUT_VAT', '2-2200'], ['PPN masukan (cadangan)', 'INPUT_VAT', '1-3300'],
  ['Utang PPh (cadangan)', 'WHT_PAYABLE', '2-2300'], ['PPh dibayar dimuka (cadangan)', 'WHT_PREPAID', '1-3400'], ['Utang gaji', 'SALARY_PAYABLE', '2-2700'],
  // FF
  ['Talangan reimbursement FF', 'PASS_THROUGH', '1-2200', { sourceModule: 'ff' }],
]
const groups = { freight: '1100', trucking: '1200', customs: '1300', warehouse: '1400', document: '1500', origin: '1600', destination: '1600',
  insurance: '1700', surcharge: '1800', other: '1900' }
for (const [grp, n] of Object.entries(groups)) {
  rules.push([`Pendapatan ${grp}`, 'REVENUE', '4-' + n, { chargeGroup: grp }], [`Harga pokok ${grp}`, 'COST', '5-' + n, { chargeGroup: grp }])
}
rules.push(['PPN vendor ditagih sebagai biaya (Kode Biaya input_vat)', 'COST', '1-3300', { chargeGroup: 'input_vat' }])
const existing = list(await must('GET', PM + AD))
const key = (x) => [x.accountRole, x.sourceModule ?? '', x.chargeGroup ?? '', x.docType ?? '', x.entityCode ?? x.legalEntityCode ?? '', x.currencyCode ?? ''].join('|').toLowerCase()
const ex = new Set(existing.map(key))
let nr = 0
for (const [name, role, no, extra = {}] of rules) {
  if (ex.has(key({ accountRole: role, ...extra }))) continue
  await must('POST', PM + AD, { name, accountRole: role, accountCode: ac(no), ...extra, description: DUMMY })
  nr++
}
console.log(`  Penentuan Akun: ${nr} aturan baru, ${existing.length} sudah ada`)

// 7. System Parameter buku default
const SP = '/pm/masters/system-parameters'
const sp = list(await must('GET', PM + SP)).find((x) => x.key === 'ACCT_DEFAULT_LEGAL_ENTITY')
if (sp) { if (sp.value !== le.code) await must('PUT', PM + `${SP}/${sp.code}`, { value: le.code }) }
else await must('POST', PM + SP, { name: 'Badan hukum default Akunting', key: 'ACCT_DEFAULT_LEGAL_ENTITY', value: le.code, module: 'accounting' })
console.log('  ACCT_DEFAULT_LEGAL_ENTITY =', le.code)

// 8. Buka buku, proses ulang antrean
const books = list(await must('GET', ACCT + '/acct/books'))
if (!books.find((b) => b.legalEntityCode === le.code)) {
  const b = await must('POST', ACCT + '/acct/books', { legalEntityCode: le.code })
  console.log('+ Buku dibuka:', b.legalEntityCode, b.startDate ?? b.bookStartDate ?? '')
} else console.log('= Buku sudah terbuka')
const rr = await must('POST', ACCT + '/acct/events/retry-all')
console.log('  Proses ulang antrean:', JSON.stringify(rr))
