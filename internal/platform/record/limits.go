// Package record reads form values (text, numbers, dates, lists of rows) and collects one problem per field, the
// helpers every FF document shares (copied from the Portal Master service's platform).
package record

// MaxCode is the longest code of a master record or document number the service accepts.
const MaxCode = 40
