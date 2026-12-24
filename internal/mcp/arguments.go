// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/dial"
)

// A tool call names its arguments exactly as the tool's schema does. A name
// the schema does not list is refused before the handler runs: a misspelt
// review_only that was ignored would stage an order the caller asked only to
// review.

func init() {
	// The exported Go client calls Handler and Program itself, so the check
	// is part of both and not only of the server's dispatch.
	for i := range Tools {
		t := &Tools[i]
		schema := t.JSONSchema
		t.Handler = checkedHandler(schema, t.Handler)
		if t.Program != nil {
			t.Program = checkedHandler(schema, t.Program)
		}
	}
}

type toolHandler = func(context.Context, *dial.Conn, json.RawMessage) (json.RawMessage, error)

func checkedHandler(schema json.RawMessage, next toolHandler) toolHandler {
	return func(ctx context.Context, conn *dial.Conn, args json.RawMessage) (json.RawMessage, error) {
		if err := checkArguments(schema, args); err != nil {
			return nil, err
		}
		return next(ctx, conn, args)
	}
}

// argumentSchema is the part of a tool's JSON Schema the check reads. A
// nested object without properties of its own is not checked.
type argumentSchema struct {
	Properties map[string]argumentSchema `json:"properties"`
}

// checkArguments refuses an argument object that holds a name schema does not
// list, at the top level or inside a documented object. Names match exactly:
// encoding/json alone would read "Review_Only" as review_only.
func checkArguments(schema, args json.RawMessage) error {
	if noArguments(args) {
		return nil
	}
	var s argumentSchema
	if err := json.Unmarshal(schema, &s); err != nil {
		return fmt.Errorf("tool schema: %w", err)
	}
	return checkObject("", s, args)
}

func checkObject(path string, s argumentSchema, raw json.RawMessage) error {
	var given map[string]json.RawMessage
	if err := json.Unmarshal(raw, &given); err != nil {
		if path == "" {
			return errors.New("invalid arguments: one JSON object is required")
		}
		return fmt.Errorf("invalid arguments: %s must be a JSON object", strings.TrimSuffix(path, "."))
	}
	for _, name := range slices.Sorted(maps.Keys(given)) {
		child, ok := s.Properties[name]
		if !ok {
			return unknownArgument(path, name, s)
		}
		if child.Properties != nil && string(given[name]) != "null" {
			if err := checkObject(path+name+".", child, given[name]); err != nil {
				return err
			}
		}
	}
	return nil
}

func unknownArgument(path, name string, s argumentSchema) error {
	if len(s.Properties) == 0 {
		return fmt.Errorf("unknown argument %q: this tool takes no arguments. Nothing was done", path+name)
	}
	within := "this tool"
	if path != "" {
		within = strings.TrimSuffix(path, ".")
	}
	return fmt.Errorf("unknown argument %q: %s accepts %s. Nothing was done; correct the name and call again",
		path+name, within, strings.Join(slices.Sorted(maps.Keys(s.Properties)), ", "))
}

func noArguments(args json.RawMessage) bool {
	trimmed := bytes.TrimSpace(args)
	return len(trimmed) == 0 || string(trimmed) == "null"
}

// unmarshalArgs decodes one argument object into dst. It is every handler's
// decoder. checkArguments has already refused what the schema does not list;
// a field dst lacks is refused here, so an argument the schema documents and
// the handler does not read is an error and never a silent default.
func unmarshalArgs(raw json.RawMessage, dst any) error {
	if noArguments(raw) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("invalid arguments: one JSON object is required")
	}
	return nil
}
