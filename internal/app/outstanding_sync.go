package app

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Use explicit FETCH and literal group names as a compatibility fallback.
// The primary request uses Tally's reserved group functions, which also
// support renamed groups. Both requests include subgroups and are read-only.
func outstandingFallbackXML(company, typ, id string) []byte {
	group := "Sundry Debtors"
	if typ == "payable" {
		group = "Sundry Creditors"
	}
	return []byte(fmt.Sprintf(`<ENVELOPE><HEADER><VERSION>1</VERSION><TALLYREQUEST>Export</TALLYREQUEST><TYPE>Collection</TYPE><ID>%s</ID></HEADER><BODY><DESC><STATICVARIABLES><SVCURRENTCOMPANY>%s</SVCURRENTCOMPANY><SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT></STATICVARIABLES><TDL><TDLMESSAGE><COLLECTION NAME="%s" ISMODIFY="No"><TYPE>Ledger</TYPE><CHILDOF>&quot;%s&quot;</CHILDOF><BELONGSTO>Yes</BELONGSTO><FETCH>Name,Parent,GUID,ClosingBalance</FETCH><COMPUTE>TBClosingBalance : $ClosingBalance</COMPUTE></COLLECTION></TDLMESSAGE></TDL></DESC></BODY></ENVELOPE>`, id, escXML(company), id, group))
}

// Unlike parseAmount, reject missing, non-numeric, ambiguous or non-finite
// values rather than treating them as zero. Explicit zero is valid evidence.
func outstandingBalanceValue(raw string) (float64, bool) {
	raw = strings.TrimSpace(strings.ReplaceAll(raw, "\u00a0", " "))
	upper := strings.ToUpper(raw)
	side := ""
	for _, suffix := range []string{"DR", "CR"} {
		if strings.HasSuffix(upper, suffix) {
			side = suffix
			raw = strings.TrimSpace(raw[:len(raw)-2])
			break
		}
	}
	raw = strings.TrimSpace(strings.TrimPrefix(raw, "₹"))
	raw = strings.ReplaceAll(raw, ",", "")
	if raw == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	if side == "DR" {
		v = -math.Abs(v)
	} else if side == "CR" {
		v = math.Abs(v)
	}
	return v, true
}

// A valid collection must contain named ledger rows with an explicit
// closing balance for every row. Do not publish a partial or empty
// collection as zero outstanding. Named zero-balance rows are valid.
func verifiedOutstandingParties(b []byte) ([]OutstandingParty, error) {
	root, err := parseTree(b)
	if err != nil {
		return nil, err
	}
	var ns []*xnode
	nodesByName(root, "LEDGER", &ns)
	if len(ns) == 0 {
		return nil, errors.New("no ledger rows in outstanding response")
	}
	out := make([]OutstandingParty, 0, len(ns))
	seen := map[string]bool{}
	for _, n := range ns {
		name := directChild(n, "NAME")
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" || seen[key] {
			return nil, errors.New("missing or repeated ledger name in outstanding response")
		}
		seen[key] = true
		raw := directChild(n, "CLOSINGBALANCE")
		if raw == "" {
			raw = directChild(n, "TBCLOSINGBALANCE")
		}
		v, ok := outstandingBalanceValue(raw)
		if !ok {
			return nil, errors.New("a ledger has no readable closing balance")
		}
		if v != 0 {
			out = append(out, OutstandingParty{Party: name, Amount: math.Abs(v), DrCr: balanceSide(v), Parent: directChild(n, "PARENT"), GUID: directChild(n, "GUID")})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Amount > out[j].Amount })
	return out, nil
}

func (s *Server) readOutstandingPartyBalances(company, typ, group, id string) ([]OutstandingParty, int64, error) {
	label := strings.Title(typ) + " party balances"
	b, d, _, err := s.tally.request(label, company, partyBalancesXML(company, group, id), 0)
	if err != nil {
		// Transport, cooldown and explicit Tally errors are not empty reports.
		return nil, d, err
	}
	rows, err := verifiedOutstandingParties(b)
	if err == nil {
		return rows, d, nil
	}
	firstErr := err
	b, fallbackDuration, _, err := s.tally.request(label+" compatibility", company, outstandingFallbackXML(company, typ, id+"Fallback"), 0)
	d += fallbackDuration
	if err == nil {
		rows, err = verifiedOutstandingParties(b)
	}
	if err != nil {
		return nil, d, fmt.Errorf("outstanding balance not verified (primary: %v; compatibility: %v) — last saved figures kept", firstErr, err)
	}
	return rows, d, nil
}
