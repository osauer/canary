// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstmt

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func yearOfRates(rows int) []byte {
	var b strings.Builder
	b.WriteString(`<FlexQueryResponse><FlexStatements><FlexStatement accountId="U1234567" fromDate="20260101" toDate="20260102" whenGenerated="20260103;120000"><ConversionRates>`)
	for i := range rows {
		fmt.Fprintf(&b, `<ConversionRate reportDate="20260102" fromCurrency="C%d" toCurrency="EUR" rate="1.5"/>`, i)
	}
	b.WriteString(`</ConversionRates><EquitySummaryInBase><EquitySummaryByReportDateInBase reportDate="20260102" total="1"/></EquitySummaryInBase></FlexStatement></FlexStatements></FlexQueryResponse>`)
	return []byte(b.String())
}

// Seven sections are read from one report, and each once lexed the whole XML
// for itself. On a year of reports that was most of the daemon's start.
func TestAReportIsLexedOnce(t *testing.T) {
	data := yearOfRates(3000)
	lex := testing.AllocsPerRun(1, func() {
		dec := xml.NewDecoder(strings.NewReader(string(data)))
		for {
			if _, err := dec.RawToken(); errors.Is(err, io.EOF) {
				return
			} else if err != nil {
				t.Fatal(err)
			}
		}
	})
	parse := testing.AllocsPerRun(1, func() {
		if _, err := Parse(data); err != nil {
			t.Fatal(err)
		}
	})
	t.Logf("lexing %.0f allocations, parsing %.0f", lex, parse)
	if parse > 5*lex {
		t.Fatalf("parsing costs %.0f allocations, lexing once %.0f: the report is lexed more than once", parse, lex)
	}
}

// Replaying the lexed report gives every section, and every refusal, exactly
// what reading the bytes gives it.
func TestReplayedReportsParseAsTheirBytesDo(t *testing.T) {
	statement := func(body string) string {
		return `<FlexQueryResponse><FlexStatements><FlexStatement accountId="U1234567" fromDate="20260102" toDate="20260102" whenGenerated="20260103;120000">` + body + `</FlexStatement></FlexStatements></FlexQueryResponse>`
	}
	cases := map[string]string{
		"rates":            string(yearOfRates(20)),
		"declaration":      `<?xml version="1.0" encoding="UTF-8"?>` + "\n" + statement(`<!-- note --><CashTransactions><CashTransaction transactionID="1" type="Dividends" amount="1" dateTime="20260102"/></CashTransactions>`),
		"entities":         statement(`<CashTransactions><CashTransaction transactionID="1" type="Other &amp; more" description="a &lt; b" amount="1" dateTime="20260102"/></CashTransactions>`),
		"namespaced":       strings.Replace(statement(`<x:Trades/>`), "<FlexQueryResponse>", `<FlexQueryResponse xmlns="urn:a" xmlns:x="urn:b">`, 1),
		"empty":            "",
		"not xml":          "malformed",
		"cut short":        statement("")[:120],
		"crossed tags":     statement("<Trades><Trade></Trades></Trade>"),
		"trailing garbage": statement("") + "</extra>",
		"second root":      statement("") + "<other/>",
		"bad attribute":    statement(`<Trades><Trade conid=5/></Trades>`),
		"bad entity":       statement(`<Trades><Trade symbol="&nope;"/></Trades>`),
		"bad row":          statement(`<Trades><Trade conid="abc"/></Trades>`),
		"envelope":         `<FlexStatementResponse><Status>Fail</Status></FlexStatementResponse>`,
	}
	names, err := filepath.Glob("testdata/*.xml")
	if err != nil || len(names) == 0 {
		t.Fatalf("fixtures: %v %v", names, err)
	}
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		cases[name] = string(data)
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			replayed, replayErr := parseDocument(t.Context(), lexDocument(t.Context(), []byte(body)))
			direct, directErr := parseDocument(t.Context(), document{data: []byte(body)})
			if fmt.Sprint(replayErr) != fmt.Sprint(directErr) {
				t.Fatalf("replayed: %v\nfrom the bytes: %v", replayErr, directErr)
			}
			if !reflect.DeepEqual(replayed, direct) {
				t.Fatalf("replayed: %+v\nfrom the bytes: %+v", replayed, direct)
			}
		})
	}
}
