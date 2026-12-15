package app

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestVerifiedOutstandingBalances(t *testing.T) {
	for _, tc := range []struct {
		xml string
		valid bool
		count int
	}{
		{`<COLLECTION><LEDGER NAME="A"><CLOSINGBALANCE>0</CLOSINGBALANCE></LEDGER></COLLECTION>`, true, 0},
		{`<COLLECTION><LEDGER NAME="A"><TBCLOSINGBALANCE>1,250 Dr</TBCLOSINGBALANCE></LEDGER></COLLECTION>`, true, 1},
		{`<COLLECTION/>`, false, 0},
		{`<COLLECTION><LEDGER NAME="A"><CLOSINGBALANCE>unavailable</CLOSINGBALANCE></LEDGER></COLLECTION>`, false, 0},
		{`<COLLECTION><LEDGER NAME="A"><CLOSINGBALANCE>-100</CLOSINGBALANCE></LEDGER><LEDGER NAME="B"/></COLLECTION>`, false, 0},
	} {
		rows, err := verifiedOutstandingParties([]byte(tc.xml))
		if (err == nil) != tc.valid || len(rows) != tc.count {
			t.Fatalf("unexpected result for %s: %+v, %v", tc.xml, rows, err)
		}
		if tc.count == 1 && (rows[0].Amount != 1250 || rows[0].DrCr != "Dr") {
			t.Fatalf("incorrect balance: %+v", rows)
		}
	}
}

func TestOutstandingCompatibilityBothDirections(t *testing.T) {
	s, ts := testServerWithTally(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(string(b), "TBReceivablePartiesFallback"):
			io.WriteString(w, `<COLLECTION><LEDGER NAME="Buyer"><TBCLOSINGBALANCE>-1250</TBCLOSINGBALANCE></LEDGER></COLLECTION>`)
		case strings.Contains(string(b), "TBPayablePartiesFallback"):
			io.WriteString(w, `<COLLECTION><LEDGER NAME="Supplier"><TBCLOSINGBALANCE>800</TBCLOSINGBALANCE></LEDGER></COLLECTION>`)
		default:
			io.WriteString(w, `<COLLECTION/>`)
		}
	})
	defer ts.Close()
	for typ, total := range map[string]float64{"receivable":1250, "payable":800} {
		x, err := s.getOutstanding("Demo", typ, true)
		if err != nil || !x.Live || x.Total != total || x.Count != 1 {
			t.Fatalf("%s: %+v, %v", typ, x, err)
		}
	}
}

func TestOutstandingUnverifiedResponseKeepsCache(t *testing.T) {
	s, ts := testServerWithTally(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<COLLECTION/>`)
	})
	defer ts.Close()
	now := time.Now()
	old := OutstandingData{Total: 300, Count: 1, Parties: []OutstandingParty{{Party:"Buyer",Amount:300}}}
	if err := s.cache.Put("receivable-party","Demo","",old,now); err != nil { t.Fatal(err) }
	x, err := s.getOutstanding("Demo","receivable",true)
	if err != nil || x.Live || !x.Stale || x.Total != 300 || x.LiveError == "" {
		t.Fatalf("cache not preserved: %+v, %v",x,err)
	}
}

func TestOutstandingNamesAndDuplicateRecords(t *testing.T) {
	xml := `<COLLECTION>
		<LEDGER><LANGUAGENAME.LIST><NAME.LIST><NAME>Buyer</NAME><NAME>Buyer Alias</NAME></NAME.LIST></LANGUAGENAME.LIST><CLOSINGBALANCE>-1250</CLOSINGBALANCE><GUID>buyer-guid</GUID><DETAILS><LEDGER><NAME>Not a party</NAME></LEDGER></DETAILS></LEDGER>
		<LEDGER NAME="Buyer"><CLOSINGBALANCE>-1250</CLOSINGBALANCE><GUID>buyer-guid</GUID></LEDGER>
		<LEDGER><TBPARTYNAME>Supplier</TBPARTYNAME><TBCLOSINGBALANCE>800</TBCLOSINGBALANCE></LEDGER>
		<LEDGER><NAME.LIST><NAME>Settled</NAME></NAME.LIST><CLOSINGBALANCE>0</CLOSINGBALANCE></LEDGER>
	</COLLECTION>`
	rows, err := verifiedOutstandingParties([]byte(xml))
	if err != nil || len(rows) != 2 || rows[0].Party != "Buyer" || rows[0].Amount != 1250 || rows[1].Party != "Supplier" || rows[1].Amount != 800 {
		t.Fatalf("unexpected parties: %+v, %v", rows, err)
	}
}

func TestOutstandingRejectsConflictingDuplicatesAndUnknownNames(t *testing.T) {
	for _, xml := range []string{
		`<COLLECTION><LEDGER NAME="A"><CLOSINGBALANCE>-100</CLOSINGBALANCE></LEDGER><LEDGER NAME="A"><CLOSINGBALANCE>-200</CLOSINGBALANCE></LEDGER></COLLECTION>`,
		`<COLLECTION><LEDGER NAME="A"><CLOSINGBALANCE>-100</CLOSINGBALANCE><GUID>one</GUID></LEDGER><LEDGER NAME="A"><CLOSINGBALANCE>-100</CLOSINGBALANCE><GUID>two</GUID></LEDGER></COLLECTION>`,
		`<COLLECTION><LEDGER><ADDRESS><NAME>Not a ledger name</NAME></ADDRESS><CLOSINGBALANCE>-100</CLOSINGBALANCE></LEDGER></COLLECTION>`,
		`<COLLECTION><LEDGER NAME="A"><GUID>one</GUID><CLOSINGBALANCE>-100</CLOSINGBALANCE></LEDGER><LEDGER NAME="B"><GUID>one</GUID><CLOSINGBALANCE>-100</CLOSINGBALANCE></LEDGER></COLLECTION>`,
	} {
		if rows, err := verifiedOutstandingParties([]byte(xml)); err == nil || rows != nil {
			t.Fatalf("accepted unverified reply: %+v, %v", rows, err)
		}
	}
}
