package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"alir.local/acct-service/internal/pm"
)

// DimValue is one dimension value of a set as journals keep it.
type DimValue struct {
	ID   string `json:"id"`
	Code string `json:"code"`
	Name string `json:"name"`
}

// dimSet is a resolved set of dimension values, by alias.
type dimSet map[string]DimValue

func (d dimSet) key() string {
	keys := make([]string, 0, len(d))
	for k := range d {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + d[k].ID
	}
	return strings.Join(parts, ";")
}

// Codes is the set as alias → value code (how a journal line is written back into a form).
func (d dimSet) codes() map[string]string {
	out := map[string]string{}
	for k, v := range d {
		out[k] = v.Code
	}
	return out
}

// resolveDims checks the dimension values of a line (alias → value code) against Portal Master and completes the
// hierarchy: a block names its division and estate (K18 generic: any dimension with a parent dimension). A value given
// for a parent that contradicts the child is a problem. The dimension must be used by the book's legal entity.
func (s *Service) resolveDims(ctx context.Context, tid string, b Book, in map[string]string) (dimSet, []string, error) {
	out := dimSet{}
	if len(in) == 0 {
		return out, nil, nil
	}
	dims, err := s.PM.Dimensions(ctx, tid)
	if err != nil {
		return nil, nil, err
	}
	byAlias := map[string]pm.Dimension{}
	byID := map[string]pm.Dimension{}
	for _, d := range dims {
		byAlias[d.Alias] = d
		byID[d.ID] = d
	}
	var probs []string
	given := map[string]string{}
	for alias, code := range in {
		a := strings.ToUpper(strings.TrimSpace(alias))
		c := strings.TrimSpace(code)
		if c != "" {
			given[a] = c
		}
	}
	aliases := make([]string, 0, len(given))
	for a := range given {
		aliases = append(aliases, a)
	}
	sort.Strings(aliases)
	for _, a := range aliases {
		code := given[a]
		d, ok := byAlias[a]
		switch {
		case !ok:
			probs = append(probs, fmt.Sprintf("Dimensi %s tidak dikenal di Portal Master.", a))
			continue
		case !d.Active:
			probs = append(probs, fmt.Sprintf("Dimensi %s nonaktif.", d.Name))
			continue
		case !d.AllEntities && !containsFold(d.LegalEntityCodes, b.LegalEntityCode):
			probs = append(probs, fmt.Sprintf("Dimensi %s tidak dipakai badan hukum %s.", d.Name, b.Abbreviation))
			continue
		}
		if d.ValueSource == "org_unit" {
			u, err := s.PM.OrgUnit(ctx, tid, code)
			if errors.Is(err, pm.ErrNotFound) || (err == nil && !u.Active) {
				probs = append(probs, fmt.Sprintf("%s: unit %s tidak ditemukan atau nonaktif.", d.Name, code))
				continue
			}
			if err != nil {
				return nil, nil, err
			}
			put(out, a, DimValue{u.ID, u.Code, u.Name}, &probs, d.Name)
			continue
		}
		v, err := s.PM.DimensionValue(ctx, tid, code)
		if errors.Is(err, pm.ErrNotFound) || (err == nil && v.DimensionAlias != a) {
			probs = append(probs, fmt.Sprintf("%s: nilai %s tidak ditemukan di dimensi ini.", d.Name, code))
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if !v.Active {
			probs = append(probs, fmt.Sprintf("%s: nilai %s nonaktif.", d.Name, v.Name))
			continue
		}
		put(out, a, DimValue{v.ID, v.Code, v.Name}, &probs, d.Name)
		// up the hierarchy: the parent dimension takes the value's parent
		cur, curDim := v, d
		for depth := 0; curDim.ParentID != nil && cur.ParentCode != nil && depth < 10; depth++ {
			pd, ok := byID[*curDim.ParentID]
			if !ok {
				break
			}
			pv, err := s.PM.DimensionValue(ctx, tid, *cur.ParentCode)
			if errors.Is(err, pm.ErrNotFound) {
				break
			}
			if err != nil {
				return nil, nil, err
			}
			if g, ok := given[pd.Alias]; ok && !strings.EqualFold(g, pv.Code) {
				probs = append(probs, fmt.Sprintf("%s berada di %s %s, bukan %s.", cur.Name, pd.Name, pv.Name, g))
			}
			put(out, pd.Alias, DimValue{pv.ID, pv.Code, pv.Name}, &probs, pd.Name)
			cur, curDim = pv, pd
		}
	}
	return out, probs, nil
}

func put(set dimSet, alias string, v DimValue, probs *[]string, name string) {
	if old, ok := set[alias]; ok && old.ID != v.ID {
		*probs = append(*probs, fmt.Sprintf("%s terisi dua nilai berbeda (%s dan %s).", name, old.Name, v.Name))
		return
	}
	set[alias] = v
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

// checkDimRules applies an account's dimension rules (required / forbidden) to a resolved set.
func checkDimRules(a pm.Account, set dimSet) []string {
	var probs []string
	for _, r := range a.Dimensions {
		_, has := set[r.DimensionAlias]
		switch {
		case r.Rule == "required" && !has:
			probs = append(probs, fmt.Sprintf("Akun %s wajib berdimensi %s.", a.AccountNo, r.DimensionAlias))
		case r.Rule == "forbidden" && has:
			probs = append(probs, fmt.Sprintf("Akun %s tidak boleh berdimensi %s.", a.AccountNo, r.DimensionAlias))
		}
	}
	return probs
}

// dimSetID is the id of a set, made when new.
func (s *Service) dimSetID(ctx context.Context, set dimSet) (string, error) {
	key := set.key()
	raw, _ := json.Marshal(set)
	var id string
	err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.dim_set (set_key, dims) VALUES ($1, $2) ON CONFLICT (tenant_id, set_key) DO NOTHING RETURNING id`, key, raw).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = s.DB.Q(ctx).QueryRow(ctx, `SELECT id FROM acct.dim_set WHERE set_key = $1`, key).Scan(&id)
	}
	return id, err
}
