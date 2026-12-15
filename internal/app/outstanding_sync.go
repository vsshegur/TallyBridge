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
	return []byte(fmt.Sprintf(`<ENVELOPE><HEADER><VERSION>1</VERSION><TALLYREQUEST>Export</TALLYREQUEST><TYPE>Collection</TYPE><ID>%s</ID></HEADER><BODY><DESC><STATICVARIABLES><SVCURRENTCOMPANY>%s</SVCURRENTCOMPANY><SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT></STATICVARIABLES><TDL><TDLMESSAGE><COLLECTION NAME="%s" ISMODIFY="No"><TYPE>Ledger</TYPE><CHILDOF>&quot;%s&quot;</CHILDOF><BELONGSTO>Yes</BELONGSTO><FETCH>Name,Parent,GUID,ClosingBalance</FETCH><COMPUTE>TBPartyName : $Name</COMPUTE><COMPUTE>TBClosingBalance : $ClosingBalance</COMPUTE></COLLECTION></TDLMESSAGE></TDL></DESC></BODY></ENVELOPE>`, id, escXML(company), id, group))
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

// Tally can serialize the Name method as a name list, even when Name
// was requested explicitly. Only look in known name containers; never
// pick a NAME belonging to a nested accounting object or mailing address.
func outstandingLedgerName(n *xnode) string {
	if name := directChild(n, "TBPARTYNAME"); name != "" {
		return name
	}
	if name := directChild(n, "NAME", "LEDGERNAME"); name != "" {
		return name
	}
	for _, child := range n.Children {
		if child.Name == "NAME.LIST" {
			if name := directChild(child, "NAME"); name != "" {
				return name
			}
		}
		if child.Name == "LANGUAGENAME.LIST" {
			for _, names := range child.Children {
				if names.Name == "NAME.LIST" {
					if name := directChild(names, "NAME"); name != "" {
						return name
					}
				}
			}
		}
	}
	return ""
}

// Collect ledger objects, not nested LEDGER references inside their fields.
func outstandingLedgerObjects(n *xnode, out *[]*xnode) {
	if n.Name == "LEDGER" {
		*out = append(*out, n)
		return
	}
	for _, child := range n.Children {
		outstandingLedgerObjects(child, out)
	}
}

// Require an explicit numeric balance for every object. Identical repeated
// records are counted once; conflicting duplicates are never silently summed
// or discarded. Empty or partial replies must not replace saved data.
func verifiedOutstandingParties(b []byte) ([]OutstandingParty, error) {
	root, err := parseTree(b)
	if err != nil {
		return nil, err
	}
	var ns []*xnode
	outstandingLedgerObjects(root, &ns)
	if len(ns) == 0 {
		return nil, errors.New("no ledger rows in outstanding response")
	}
	type ledgerRecord struct {
		value float64
		parent string
		guid string
	}
	out := make([]OutstandingParty, 0, len(ns))
	seen := map[string]ledgerRecord{}
	guidNames := map[string]string{}
	for i, n := range ns {
		name := outstandingLedgerName(n)
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" {
			return nil, fmt.Errorf("ledger row %d of %d has no recognizable name (NAME, NAME.LIST, LANGUAGENAME.LIST or TBPARTYNAME)", i+1, len(ns))
		}
		raw := directChild(n, "CLOSINGBALANCE")
		if raw == "" {
			raw = directChild(n, "TBCLOSINGBALANCE")
		}
		v, ok := outstandingBalanceValue(raw)
		if !ok {
			return nil, fmt.Errorf("ledger row %d of %d has no readable closing balance", i+1, len(ns))
		}
		parent := directChild(n, "PARENT")
		guid := directChild(n, "GUID")
		guidKey := strings.ToLower(guid)
		if guidKey != "" {
			if previous, exists := guidNames[guidKey]; exists && previous != key {
				return nil, fmt.Errorf("ledger row %d of %d repeats an identity with a different name", i+1, len(ns))
			}
			guidNames[guidKey] = key
		}
		if prior, exists := seen[key]; exists {
			if prior.value != v ||
				(prior.guid != "" && guid != "" && !strings.EqualFold(prior.guid, guid)) ||
				(prior.parent != "" && parent != "" && !strings.EqualFold(prior.parent, parent)) {
				return nil, fmt.Errorf("ledger row %d of %d has conflicting duplicate balances or identity", i+1, len(ns))
			}
			// Keep newly available identity metadata so later duplicates
			// cannot hide a conflict behind a blank first record.
			if prior.guid == "" { prior.guid = guid }
			if prior.parent == "" { prior.parent = parent }
			seen[key] = prior
			continue
		}
		seen[key] = ledgerRecord{value: v, parent: parent, guid: guid}
		if v != 0 {
			out = append(out, OutstandingParty{Party: name, Amount: math.Abs(v), DrCr: balanceSide(v), Parent: parent, GUID: guid})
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
