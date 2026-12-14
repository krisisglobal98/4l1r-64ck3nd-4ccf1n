// Development only: Kas & Bank data for GEX (Phase 2 stage 2F), through the APIs; safe to run again.
// One Kas & Bank account per bank account (decision P2): BCA (all FF payments so far) keeps 1-1200, Danamon USD 1-1300,
// the others get their own accounts; a petty cash box on 1-1100; a sample BCA CSV profile (an assumption) on BCA.
// Run: ALIR_USER=… ALIR_PASSWORD=… [ALIR_TENANT=gex] node seeds/dev/gex-cash.mjs
import { client, AUTH, PM } from './api.mjs'

const USER = process.env.ALIR_USER, PASSWORD = process.env.ALIR_PASSWORD, TENANT = process.env.ALIR_TENANT ?? 'gex'
if (!USER || !PASSWORD) { console.error('Isi ALIR_USER dan ALIR_PASSWORD (admin perusahaan GEX).'); process.exit(1) }
const lr = await fetch(AUTH + '/auth/login', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ username: USER, password: PASSWORD, tenant: TENANT }) })
const lb = await lr.json().catch(() => ({}))
if (!lb.token) { console.error('Login gagal:', lr.status, lb.code ?? '', lb.message ?? ''); process.exit(1) }
const c = client(lb.token)
const DUMMY = 'DUMMY dev (Kas & Bank 2026-12-14): ganti dengan data resmi.'
const list = (b) => Array.isArray(b) ? b : (b?.items ?? [])
async function must(method, url, body, ok = [200, 201]) {
  const r = await c(method, url, body)
  if (!ok.includes(r.status)) throw new Error(`${method} ${url} → ${r.status} ${JSON.stringify(r.body).slice(0, 400)}`)
  return r.body
}

// 1. own Kas & Bank accounts
const ACC = '/pm/masters/accounts'
let accounts = list(await must('GET', PM + ACC))
const byNo = (no) => accounts.find((a) => a.accountNo === no)
for (const [no, name] of [['1-1210', 'Bank DUMMY IDR'], ['1-1220', 'Bank Citibank IDR'], ['1-1310', 'Bank DUMMY USD']]) {
  if (byNo(no)) continue
  await must('POST', PM + ACC, { accountNo: no, name, accountType: 'cash_bank', parentCode: byNo('1-1000').code, controlKind: 'bank', cashFlowCategory: 'operating', description: DUMMY })
  console.log('+ akun', no, name)
}
accounts = list(await must('GET', PM + ACC))
const BK = '/pm/masters/company-bank-accounts'
for (const [code, no] of [['MRP001', '1-1210'], ['MRP005', '1-1220'], ['MRP002', '1-1310'], ['MRP003', '1-1200'], ['MRP004', '1-1300']]) {
  await must('PUT', PM + `${BK}/${code}`, { glAccountCode: byNo(no).code })
}
console.log('  rekening: satu akun buku besar per rekening')

// 2. sample BCA CSV profile (KlikBCA Bisnis style: one amount column with CR/DB)
const SP = '/pm/masters/bank-statement-profiles'
let prof = list(await must('GET', PM + SP)).find((p) => p.name === 'BCA CSV (contoh)')
if (!prof) {
  prof = await must('POST', PM + SP, { name: 'BCA CSV (contoh)', fileFormat: 'csv', csvDelimiter: ',', headerMarker: 'Tanggal Transaksi', colDate: 'Tanggal Transaksi',
    colDescription: 'Keterangan', colReference: 'Cabang', colAmount: 'Jumlah', colBalance: 'Saldo', dateFormats: 'dd/MM/yyyy', thousandSeparator: ',', decimalSeparator: '.',
    ignorePrefixes: 'Saldo Awal; Mutasi Kredit; Mutasi Debet; Saldo Akhir', assumption: true, description: 'Contoh dari format umum unduhan CSV KlikBCA Bisnis; belum diuji dengan file nyata. ' + DUMMY })
  console.log('+ profil', prof.code, prof.name)
}
await must('PUT', PM + `${BK}/MRP003`, { statementProfileCode: prof.code })

// 3. petty cash box
const banks = list(await must('GET', PM + BK))
if (!banks.find((b) => b.kind === 'cash')) {
  const idr = list(await must('GET', PM + '/pm/masters/currencies')).find((x) => x.isoCode === 'IDR').code
  const k = await must('POST', PM + BK, { name: 'Kas Kecil Kantor Jakarta', kind: 'cash', accountName: 'PT. GLOBALINDO EXPRESS CARGO', currencyCode: idr,
    cashCeiling: 5000000, glAccountCode: byNo('1-1100').code, purpose: 'operational', description: DUMMY })
  console.log('+ kas kecil', k.code)
}
console.log('Selesai.')
