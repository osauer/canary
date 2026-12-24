// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstmt

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
)

// document is one report. Each section is read in its own pass over the XML,
// and lexing the text is nearly all of a pass, so a well-formed report is
// lexed once and its tokens are replayed to every pass.
type document struct {
	data []byte
	// tokens is nil for a report the passes must read from data.
	tokens []xml.Token
}

// lexDocument lexes data once. A report that is not plain, well-formed XML
// without namespaces keeps no tokens: each pass then reads the bytes itself,
// and refuses them in the decoder's own words.
func lexDocument(ctx context.Context, data []byte) document {
	report := document{data: data}
	dec := xml.NewDecoder(contextReader{ctx, bytes.NewReader(data)})
	var tokens []xml.Token
	var open []string
	for {
		token, err := dec.RawToken()
		if errors.Is(err, io.EOF) && len(open) == 0 {
			report.tokens = tokens
			return report
		}
		if err != nil {
			return report
		}
		switch t := token.(type) {
		case xml.StartElement:
			if t.Name.Space != "" {
				return report
			}
			for _, attr := range t.Attr {
				if attr.Name.Space != "" || attr.Name.Local == "xmlns" {
					return report
				}
			}
			open = append(open, t.Name.Local)
		case xml.EndElement:
			if len(open) == 0 || t.Name.Space != "" || open[len(open)-1] != t.Name.Local {
				return report
			}
			open = open[:len(open)-1]
		}
		tokens = append(tokens, xml.CopyToken(token))
	}
}

// decoder starts a pass over the report from its beginning.
func (d document) decoder(ctx context.Context) *xml.Decoder {
	if d.tokens == nil {
		return xml.NewDecoder(contextReader{ctx, bytes.NewReader(d.data)})
	}
	return xml.NewTokenDecoder(&tokenReplay{ctx: ctx, tokens: d.tokens})
}

func (d document) unmarshal(ctx context.Context, out any) error {
	return d.decoder(ctx).Decode(out)
}

// tokenReplay hands out lexed tokens. The passes read them and never edit
// them.
type tokenReplay struct {
	ctx    context.Context
	tokens []xml.Token
}

func (r *tokenReplay) Token() (xml.Token, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if len(r.tokens) == 0 {
		return nil, io.EOF
	}
	token := r.tokens[0]
	r.tokens = r.tokens[1:]
	return token, nil
}
