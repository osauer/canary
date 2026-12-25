// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfiles

import (
	"fmt"
	"os"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/osauer/canary/v5/internal/register"
	"github.com/osauer/canary/v5/internal/risk"
)

// LoadConstitution reads the risk constitution at path and says whether it is
// still Canary's unreviewed template. There is no default constitution: an
// absent file is os.ErrNotExist.
func LoadConstitution(path string) (*risk.Constitution, string, error) {
	if strings.TrimSpace(path) == "" {
		return nil, "", os.ErrNotExist
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	c, err := parseConstitution(data, "parse risk policy "+path)
	if err != nil {
		return nil, "", err
	}
	return c, FileReview(data), nil
}

// ParseConstitution reads a constitution as LoadConstitution does: strictly,
// validated, and only when this build serves every rule it writes live.
func ParseConstitution(data []byte) (*risk.Constitution, error) {
	return parseConstitution(data, "parse")
}

func parseConstitution(data []byte, step string) (*risk.Constitution, error) {
	c, err := decodeConstitution(data, step)
	if err != nil {
		return nil, err
	}
	if err := validateRegisterBuild(c); err != nil {
		return nil, err
	}
	return c, nil
}

// decodeConstitution decodes strictly and validates; step names the decode in
// its error.
func decodeConstitution(data []byte, step string) (*risk.Constitution, error) {
	var c risk.Constitution
	md, err := toml.Decode(string(data), &c)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", step, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("unknown risk policy key(s): %s", strings.Join(keys, ", "))
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// validateRegisterBuild refuses a constitution that writes a register entry
// live on a compiled rule this build serves no rows for: a live entry either
// produces rows or the file does not load, and the last good policy stays
// (strategy-register.md, section 2).
func validateRegisterBuild(c *risk.Constitution) error {
	if c == nil || c.Mandate == nil {
		return nil
	}
	if refused := register.Refusals(c.Mandate.Register(), register.Catalogue()); len(refused) > 0 {
		return fmt.Errorf("risk policy refused: %s", strings.Join(refused, "; "))
	}
	return nil
}
