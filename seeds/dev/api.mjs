// Development only: service addresses (override with ALIR_AUTH_URL, ALIR_PM_URL, ALIR_ACCT_URL) and an authorised fetch.
const env = process.env
export const AUTH = env.ALIR_AUTH_URL ?? 'http://localhost:8083', PM = env.ALIR_PM_URL ?? 'http://localhost:8081', ACCT = env.ALIR_ACCT_URL ?? 'http://localhost:8115'
export function client(token) {
  return async (method, url, body) => {
    const r = await fetch(url, { method, headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) })
    const t = await r.text(); let j; try { j = JSON.parse(t) } catch { j = t }
    return { status: r.status, body: j }
  }
}
