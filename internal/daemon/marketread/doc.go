// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package marketread reads the US session so far from what one look at the
// market acquired: the index against the prior range, the volume's pace, VIX,
// the leaders against their gaps, the held names and, before the open, what the
// futures indicate. It draws the tags, returns every threshold it drew them at,
// and says of whatever is missing why. It asks the broker for nothing.
package marketread
