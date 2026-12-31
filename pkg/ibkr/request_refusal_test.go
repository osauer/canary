// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The exercise request ends with the fields IBKR's client sends at each server
// version (EClient.exerciseOptions): manualOrderTime from 180, customerAccount
// from 183 and professionalCustomer from 184. A field too few or too many
// shifts what the broker reads.
func TestExerciseRequestEndsAsIBKRsClientSendsIt(t *testing.T) {
	t.Parallel()
	for version, want := range map[int][]string{
		169: {"0"}, 179: {"0"}, 180: {"0", ""}, 182: {"0", ""}, 183: {"0", "", ""}, 184: {"0", "", "", "0"}, 203: {"0", "", "", "0"},
	} {
		conn := NewConnection(&ConnectionConfig{Host: "127.0.0.1", Port: 7497, ClientID: 1})
		t.Cleanup(conn.rateLimiter.Stop)
		setServerVersionReady(conn, version)
		msg, err := conn.encodeExerciseOptionsMessage(validOptionExerciseRequestForTest())
		if err != nil {
			t.Fatal(err)
		}
		// The four-byte message id, then one terminated field each: seventeen
		// up to and including override.
		fields := strings.Split(strings.TrimSuffix(string(msg[4:]), "\x00"), "\x00")
		if len(fields) < 17 || !slices.Equal(fields[16:], want) {
			t.Errorf("server version %d: %d fields %q, want the last to be %q", version, len(fields), fields, want)
		}
	}
}

// From server version 201 the broker sends a request's error as a protocol
// buffer notice. A settlement probe ends on it with the broker's code, as on
// the text message, and the broker's prose reaches no notice handler.
func TestSettlementProbesEndOnAProtobufRefusal(t *testing.T) {
	t.Parallel()
	const prose = "synthetic refusal naming a private account"
	for name, start := range map[string]func(*Connector) <-chan [2]string{
		"settlement": func(c *Connector) <-chan [2]string {
			out := make(chan [2]string, 1)
			go func() {
				r := c.RequestSettlementCashProbe(t.Context(), 2*time.Second)
				out <- [2]string{r.Status, strconv.Itoa(r.BrokerErrorCode)}
			}()
			return out
		},
		"currency": func(c *Connector) <-chan [2]string {
			out := make(chan [2]string, 1)
			go func() {
				r := c.RequestCurrencySettlementProbe(t.Context(), 2*time.Second)
				out <- [2]string{r.Status, strconv.Itoa(r.BrokerErrorCode)}
			}()
			return out
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, conn, wire := settlementConnectorFixture(t)
			var heard []*systemNotification
			conn.RegisterHandler(msgSystemNotification, func(fields []string) {
				if note, err := parseSystemNotificationPayload([]byte(fields[1])); err == nil {
					heard = append(heard, note)
				}
			})
			done := start(c)
			id, _ := strconv.Atoi(probeFrames(t, wire, conn, 1)[0][2])
			conn.processMessage(systemNoticeFrame(int64(id+500), 321, "another request"))
			conn.processMessage(systemNoticeFrame(int64(id), 321, prose))
			if got := <-done; got != [2]string{"broker_error", "321"} {
				t.Fatalf("refused probe = %q, want broker_error 321", got)
			}
			if len(heard) != 2 || heard[0].message != "another request" || heard[1].tickerID != int64(id) || heard[1].code != 321 || strings.Contains(heard[1].message, prose) {
				t.Fatalf("notices after the probe: %+v", heard)
			}
		})
	}
}

// A contract lookup is over when the broker says so: its end marker without a
// listing, or a refusal in either encoding, ends the wait at once.
func TestContractDetailsFirstEndsWithTheBrokersAnswer(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answer func(conn *Connection, id int)
		code   int
	}{
		"end marker":       {answer: func(conn *Connection, id int) { conn.processMessage(inboundWireFrame("52", "1", strconv.Itoa(id))) }},
		"protobuf refusal": {code: 200, answer: func(conn *Connection, id int) { conn.processMessage(systemNoticeFrame(int64(id), 200, "none")) }},
		"text refusal":     {code: 200, answer: func(conn *Connection, id int) { conn.processMessage(conn.encodeMsg(msgErrMsg, 2, id, 200, "none")) }},
	} {
		t.Run(name, func(t *testing.T) {
			_, conn, _ := settlementConnectorFixture(t)
			done := make(chan error, 1)
			go func() {
				_, err := conn.fetchContractDetailFirst(t.Context(), Contract{ConID: 880001, SecType: "BILL", Exchange: "SMART", Currency: "USD"}, 5*time.Second)
				done <- err
			}()
			id := waitForHandlerReqID(t, conn, msgContractData)
			time.Sleep(20 * time.Millisecond) // the request goes out after its handlers
			tc.answer(conn, id+1)
			tc.answer(conn, id)
			select {
			case err := <-done:
				var refused *ContractDetailsRequestError
				if err == nil || errors.As(err, &refused) != (tc.code != 0) || refused != nil && refused.Code != tc.code {
					t.Fatalf("lookup = %v, want an error of code %d", err, tc.code)
				}
			case <-time.After(time.Second):
				t.Fatal("the lookup still waits after the broker's answer")
			}
		})
	}
}
