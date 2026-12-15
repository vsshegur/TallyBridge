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
		// Tally may emit a scalar LEDGER reference before the actual objects.
		// It is not a balance row; do not invent a value for it.
		if len(n.Children) == 0 && strings.TrimSpace(n.Text) != "" {
			return
		}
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

const nativeBillsBasis = "Tally native pending bills report"
const ledgerBalancesBasis = "Tally ledger closing balances"

// Tally's native report exports BILLFIXED identity fields followed by
// sibling BILLCL (pending), BILLOP (original), and due-date fields.
// Require every bill row to have its own numeric pending amount; never
// substitute opening/original values or infer zero from an empty reply.
func verifiedNativeOutstandingBills(b []byte) ([]BillRow, error) {
	root, err := parseTree(b)
	if err != nil {
		return nil, err
	}
	rows := make([]BillRow, 0)
	count := 0
	var walk func(*xnode) error
	walk = func(n *xnode) error {
		for i := 0; i < len(n.Children); i++ {
			c := n.Children[i]
			if c.Name != "BILLFIXED" {
				if err := walk(c); err != nil { return err }
				continue
			}
			count++
			fields := append([]*xnode(nil), c.Children...)
			for i+1 < len(n.Children) {
				next := n.Children[i+1]
				switch next.Name {
				case "BILLCL", "BILLOP", "BILLDUE", "BILLOVERDUE":
					fields = append(fields, next)
					i++
				default:
					goto collected
				}
			}
		collected:
			record := &xnode{Children: fields}
			party := directChild(record, "BILLPARTY")
			ref := directChild(record, "BILLREF")
			amount := directChild(record, "BILLCL")
			pendingFields := 0
			for _, field := range fields {
				if field.Name == "BILLCL" { pendingFields++ }
			}
			v, ok := outstandingBalanceValue(amount)
			if party == "" || ref == "" || !ok || pendingFields != 1 {
				return fmt.Errorf("native bill row %d has missing/ambiguous party, reference or pending amount", count)
			}
			if v == 0 { continue }
			date := normISODate(directChild(record, "BILLDATE"))
			due := normISODate(directChild(record, "BILLDUE"))
			original, _ := outstandingBalanceValue(directChild(record, "BILLOP"))
			rows = append(rows, BillRow{Party: party, BillNumber: ref, Date: date, DueDate: due, PendingAmount: math.Abs(v), SignedAmount: v, DrCr: balanceSide(v), OriginalAmount: math.Abs(original), InvoiceDays: invoiceDays(date)})
		}
		return nil
	}
	if err := walk(root); err != nil { return nil, err }
	if count == 0 { return nil, errors.New("native report did not contain identifiable bills; empty report not verified") }
	return sortedBills(rows), nil
}

func nativeOutstandingParties(bills []BillRow) []OutstandingParty {
	type partyNet struct { name string; amount float64 }
	nets := map[string]partyNet{}
	for _, b := range bills {
		key := strings.ToLower(strings.TrimSpace(b.Party))
		p := nets[key]
		if p.name == "" { p.name = b.Party }
		p.amount += b.SignedAmount
		nets[key] = p
	}
	out := make([]OutstandingParty, 0, len(nets))
	for _, p := range nets {
		net := math.Round(p.amount*100)/100
		out = append(out, OutstandingParty{Party: p.name, Amount: math.Abs(net), DrCr: balanceSide(net)})
	}
	sort.Slice(out, func(i,j int) bool {
		if out[i].Amount == out[j].Amount { return out[i].Party < out[j].Party }
		return out[i].Amount > out[j].Amount
	})
	return out
}

func (s *Server) readOutstandingPartyBalances(company, typ, group, id string) ([]OutstandingParty, []BillRow, string, int64, error) {
	label := strings.Title(typ) + " party balances"
	b, d, _, err := s.tally.request(label, company, partyBalancesXML(company, group, id), 0)
	if err != nil {
		return nil, nil, "", d, err
	}
	rows, err := verifiedOutstandingParties(b)
	if err == nil {
		return rows, nil, ledgerBalancesBasis, d, nil
	}
	firstErr := err
	b, fallbackDuration, _, err := s.tally.request(label+" compatibility", company, outstandingFallbackXML(company, typ, id+"Fallback"), 0)
	d += fallbackDuration
	if err == nil { rows, err = verifiedOutstandingParties(b) }
	if err == nil {
		return rows, nil, ledgerBalancesBasis, d, nil
	}
	compatErr := err
	if _, _, pending := s.tally.Pending(); pending {
		return nil, nil, "", d, fmt.Errorf("outstanding balance not verified (primary: %v; compatibility: %v) — last saved figures kept", firstErr, compatErr)
	}
	report := "Bills Receivable"
	if typ == "payable" { report = "Bills Payable" }
	b, reportDuration, _, err := s.tally.request(report, company, genericReportXML(company, report), 0)
	d += reportDuration
	var bills []BillRow
	if err == nil { bills, err = verifiedNativeOutstandingBills(b) }
	if err != nil {
		return nil, nil, "", d, fmt.Errorf("outstanding not verified (ledger: %v; compatibility: %v; native %s: %v) — last saved figures kept", firstErr, compatErr, report, err)
	}
	return nativeOutstandingParties(bills), bills, nativeBillsBasis, d, nil
}

func (s *Server) savedNativeLedgerBills(company, ledger string, liveErr error) (LedgerOutstandingData, bool) {
	var result LedgerOutstandingData
	found := false
	for _, kind := range []string{"receivable-party", "payable-party"} {
		var index OutstandingData
		at, ok := s.cache.Get(kind, company, "", &index)
		if !ok || index.BalanceFrom != nativeBillsBasis { continue }
		var bills []BillRow
		net := 0.0
		for _, bill := range index.Bills {
			if strings.EqualFold(strings.TrimSpace(bill.Party), strings.TrimSpace(ledger)) {
				bills = append(bills, bill)
				net += bill.SignedAmount
			}
		}
		if len(bills) == 0 { continue }
		// Do not combine two reports for an ambiguous party identity.
		if found { return LedgerOutstandingData{}, false }
		found = true
		net = math.Round(net*100)/100
		result = LedgerOutstandingData{CommonData: CommonData{Source:"saved", Stale:true, FetchedAt:at, LiveError:liveErr.Error()}, Company:company, Ledger:ledger, Bills:sortedBills(bills), Count:len(bills), Total:math.Abs(net), DrCr:balanceSide(net), BalanceFrom:nativeBillsBasis}
		result.ShareText = ledgerOutstandingShareText(result)
	}
	return result, found
}
