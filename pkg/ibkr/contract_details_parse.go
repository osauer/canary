// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"math"
	"strconv"
	"strings"
)

func safeGet(a []string, i int) string {
	if i >= 0 && i < len(a) {
		return a[i]
	}
	return ""
}

func parseIntSafe(s string) int {
	if s == "" {
		return 0
	}
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return v
}

// normalizeWireLastTradeDate reduces a lastTradeDateOrContractMonth wire value
// to its leading date token. The gateway appends the settlement time and zone
// for options ("20260729 15:00:00 US/Central"); the official IB decoders split
// on whitespace or hyphen and keep only the first token, and everything
// downstream — optionContractKey, the persisted contract cache, and OPT
// order-contract matching — expects the bare YYYYMMDD.
func normalizeWireLastTradeDate(raw string) string {
	raw = strings.TrimSpace(raw)
	if i := strings.IndexAny(raw, " -"); i >= 0 {
		return raw[:i]
	}
	return raw
}

func parseContractDetailsLite(fields []string, expectedReqID int, serverVersion int) (*ContractDetailsLite, bool) {
	if len(fields) <= 1 {
		return nil, false
	}

	idx := 1
	version := 8
	if serverVersion < minServerVerSizeRules {
		version = parseIntSafe(safeGet(fields, idx))
		idx++
	}

	reqID := expectedReqID
	if version >= 3 {
		parsedReqID := parseIntSafe(safeGet(fields, idx))
		idx++
		if parsedReqID != 0 {
			reqID = parsedReqID
		}
	}
	if expectedReqID != 0 && reqID != expectedReqID {
		return nil, false
	}

	symbol := strings.TrimSpace(safeGet(fields, idx))
	idx++
	secType := strings.TrimSpace(safeGet(fields, idx))
	idx++

	// Last trade date / contract month — for OPT this is the expiry YYYYMMDD.
	expiry := normalizeWireLastTradeDate(safeGet(fields, idx))
	idx++
	if serverVersion >= minServerVerLastTradeDate {
		idx++
	}

	// Strike and right.
	strikeStr := safeGet(fields, idx)
	idx++
	right := strings.TrimSpace(safeGet(fields, idx))
	idx++
	strike := 0.0
	if v, err := strconv.ParseFloat(strikeStr, 64); err == nil {
		strike = v
	}

	exchange := strings.TrimSpace(safeGet(fields, idx))
	idx++
	currency := strings.TrimSpace(safeGet(fields, idx))
	idx++

	localSymbol := strings.TrimSpace(safeGet(fields, idx))
	idx++
	_ = safeGet(fields, idx) // market name
	idx++
	tradingClass := strings.TrimSpace(safeGet(fields, idx))
	idx++

	conID := parseIntSafe(safeGet(fields, idx))
	idx++
	minTick := 0.0
	if v, err := strconv.ParseFloat(strings.TrimSpace(safeGet(fields, idx)), 64); err == nil && v > 0 {
		minTick = v
	}
	idx++

	if serverVersion >= minServerVerMdSizeMultiplier && serverVersion < minServerVerSizeRules {
		idx++ // md size multiplier (deprecated)
	}

	multiplier := parseIntSafe(safeGet(fields, idx))
	idx++
	_ = safeGet(fields, idx) // order types
	idx++
	_ = safeGet(fields, idx) // valid exchanges
	idx++

	priceMagnifier := 0
	if version >= 2 {
		priceMagnifier = parseIntSafe(safeGet(fields, idx))
		idx++
	}
	underConID := 0
	if version >= 4 {
		underConID = parseIntSafe(safeGet(fields, idx))
		idx++
	}

	primaryExch := ""
	if version >= 5 {
		idx++ // long name
		primaryExch = strings.TrimSpace(safeGet(fields, idx))
		idx++
	}

	timeZoneID := ""
	tradingHours := ""
	liquidHours := ""
	if version >= 6 {
		idx++                    // contractMonth
		_ = safeGet(fields, idx) // industry: strict full-frame decoder owns classification
		idx++
		_ = safeGet(fields, idx) // category: strict full-frame decoder owns classification
		idx++
		_ = safeGet(fields, idx) // subcategory: strict full-frame decoder owns classification
		idx++
		timeZoneID = safeGet(fields, idx)
		idx++
		tradingHours = safeGet(fields, idx)
		idx++
		liquidHours = safeGet(fields, idx)
	}

	industry, category, subcategory, stockType := "", "", "", ""
	validExchanges, marketRuleIDs := "", ""
	minSize, sizeIncrement := 0.0, 0.0
	if classification, ok := parseContractDetailsClassification(fields, serverVersion); ok {
		validExchanges, marketRuleIDs = classification.validExchanges, classification.marketRuleIDs
		industry = classification.industry
		category = classification.category
		subcategory = classification.subcategory
		stockType = classification.stockType
		minSize, sizeIncrement = classification.minSize, classification.sizeIncrement
	}

	return &ContractDetailsLite{
		ValidExchanges: validExchanges, MarketRuleIDs: marketRuleIDs,
		ReqID:        reqID,
		Symbol:       symbol,
		SecType:      secType,
		Expiry:       expiry,
		Strike:       strike,
		Right:        right,
		Exchange:     exchange,
		PrimaryExch:  primaryExch,
		Currency:     currency,
		ConID:        conID,
		UnderConID:   underConID,
		LocalSymbol:  localSymbol,
		TradingClass: tradingClass,
		Multiplier:   multiplier,
		Industry:     industry,
		Category:     category,
		Subcategory:  subcategory,
		StockType:    stockType,
		TimeZoneID:   timeZoneID,
		TradingHours: tradingHours,
		LiquidHours:  liquidHours,
		MinTick:      minTick,
		MinSize:      minSize, SizeIncrement: sizeIncrement,
		PriceMagnifier: priceMagnifier,
	}, true
}

type contractDetailsClassification struct {
	validExchanges string
	marketRuleIDs  string
	industry       string
	category       string
	subcategory    string
	stockType      string
	// minSize and sizeIncrement are the broker's size rules (server 164+),
	// 0 when absent.
	minSize, sizeIncrement float64
}

// parseContractDetailsClassification follows the official contractData
// decoder from the message ID through every field after StockType. The
// classification tuple is authoritative only when the entire versioned frame
// is present, numeric/count/boolean fields have their declared wire types, and
// no unconsumed field remains other than the encoding's terminal empty field.
// The general contract parser remains tolerant so old partial fixtures can
// still supply routing fields, but a partial or shifted frame can never supply
// issuer classification.
func parseContractDetailsClassification(fields []string, serverVersion int) (contractDetailsClassification, bool) {
	cursor := contractDetailsWireCursor{fields: fields, ok: true}
	messageID, ok := cursor.integer()
	if !ok || messageID != msgContractData {
		return contractDetailsClassification{}, false
	}

	version := 8
	if serverVersion < minServerVerSizeRules {
		version, ok = cursor.integer()
		if !ok || version < 1 || version > 8 {
			return contractDetailsClassification{}, false
		}
	}
	if version >= 3 {
		if _, ok = cursor.integer(); !ok { // reqID
			return contractDetailsClassification{}, false
		}
	}

	_ = cursor.string() // symbol
	secType := cursor.string()
	_ = cursor.string() // lastTradeDateOrContractMonth
	if serverVersion >= minServerVerLastTradeDate {
		_ = cursor.string() // lastTradeDate
	}
	if !cursor.number() { // strike
		return contractDetailsClassification{}, false
	}
	_ = cursor.string()                // right
	_ = cursor.string()                // exchange
	_ = cursor.string()                // currency
	_ = cursor.string()                // localSymbol
	_ = cursor.string()                // marketName
	_ = cursor.string()                // tradingClass
	if _, ok = cursor.integer(); !ok { // conID
		return contractDetailsClassification{}, false
	}
	if !cursor.number() { // minTick
		return contractDetailsClassification{}, false
	}
	if serverVersion >= minServerVerMdSizeMultiplier && serverVersion < minServerVerSizeRules {
		if _, ok = cursor.integer(); !ok { // deprecated mdSizeMultiplier
			return contractDetailsClassification{}, false
		}
	}
	_ = cursor.string()               // multiplier is a protocol string
	_ = cursor.string()               // orderTypes
	validExchanges := cursor.string() // aligned with marketRuleIDs
	if version >= 2 {
		if _, ok = cursor.integer(); !ok { // priceMagnifier
			return contractDetailsClassification{}, false
		}
	}
	if version >= 4 {
		if _, ok = cursor.integer(); !ok { // underConID
			return contractDetailsClassification{}, false
		}
	}
	if version >= 5 {
		_ = cursor.string() // longName
		_ = cursor.string() // primaryExchange
	}

	classification := contractDetailsClassification{validExchanges: validExchanges}
	if version >= 6 {
		_ = cursor.string() // contractMonth
		classification.industry = strings.TrimSpace(cursor.string())
		classification.category = strings.TrimSpace(cursor.string())
		classification.subcategory = strings.TrimSpace(cursor.string())
		_ = cursor.string() // timeZoneID
		_ = cursor.string() // tradingHours
		_ = cursor.string() // liquidHours
	}
	if version >= 8 {
		_ = cursor.string()   // evRule
		if !cursor.number() { // evMultiplier is double in current Java/C++ clients
			return contractDetailsClassification{}, false
		}
	}
	if version >= 7 && !cursor.stringPairs() { // secIdList
		return contractDetailsClassification{}, false
	}
	if serverVersion >= minServerVerAggGroup {
		if _, ok = cursor.integer(); !ok {
			return contractDetailsClassification{}, false
		}
	}
	if serverVersion >= minServerVerUnderlyingInfo {
		_ = cursor.string() // underSymbol
		_ = cursor.string() // underSecType
	}
	if serverVersion >= minServerVerMarketRules {
		classification.marketRuleIDs = cursor.string()
	}
	if serverVersion >= minServerVerRealExpiration {
		_ = cursor.string() // realExpirationDate
	}
	if serverVersion >= minServerVerStockType {
		classification.stockType = strings.TrimSpace(cursor.string())
	}
	if serverVersion >= minServerVerFractionalSize && serverVersion < minServerVerSizeRules {
		if !cursor.number() { // deprecated sizeMinTick
			return contractDetailsClassification{}, false
		}
	}
	if serverVersion >= minServerVerSizeRules {
		// minSize, sizeIncrement, suggestedSizeIncrement
		minSize, ok1 := cursor.numberValue()
		sizeIncrement, ok2 := cursor.numberValue()
		if !ok1 || !ok2 || !cursor.number() {
			return contractDetailsClassification{}, false
		}
		classification.minSize, classification.sizeIncrement = minSize, sizeIncrement
	}
	if serverVersion >= minServerVerFundDataFields && strings.EqualFold(strings.TrimSpace(secType), "FUND") {
		for range 7 { // name through management fee
			_ = cursor.string()
		}
		for range 3 { // closed flags
			if !cursor.boolean() {
				return contractDetailsClassification{}, false
			}
		}
		for range 7 { // amount through asset type
			_ = cursor.string()
		}
	}
	if serverVersion >= minServerVerIneligibility && !cursor.stringPairs() {
		return contractDetailsClassification{}, false
	}
	if !cursor.complete() {
		return contractDetailsClassification{}, false
	}
	return classification, true
}

type contractDetailsWireCursor struct {
	fields []string
	idx    int
	ok     bool
}

func (c *contractDetailsWireCursor) string() string {
	if !c.ok || c.idx >= len(c.fields) {
		c.ok = false
		return ""
	}
	value := c.fields[c.idx]
	c.idx++
	return value
}

func (c *contractDetailsWireCursor) integer() (int, bool) {
	value := strings.TrimSpace(c.string())
	if !c.ok {
		return 0, false
	}
	if value == "" {
		return 0, true
	}
	parsed, err := strconv.Atoi(value)
	return parsed, err == nil
}

func (c *contractDetailsWireCursor) number() bool {
	value := strings.TrimSpace(c.string())
	if !c.ok || value == "" {
		return c.ok
	}
	parsed, err := strconv.ParseFloat(value, 64)
	return err == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0)
}

// numberValue is number with the value read: 0 for an empty field.
func (c *contractDetailsWireCursor) numberValue() (float64, bool) {
	value := strings.TrimSpace(c.string())
	if !c.ok || value == "" {
		return 0, c.ok
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return 0, false
	}
	return parsed, true
}

func (c *contractDetailsWireCursor) boolean() bool {
	value := strings.TrimSpace(c.string())
	return c.ok && (value == "" || value == "0" || value == "1")
}

func (c *contractDetailsWireCursor) stringPairs() bool {
	count, ok := c.integer()
	if !ok || count < 0 || count > (len(c.fields)-c.idx)/2 {
		c.ok = false
		return false
	}
	for range count {
		_ = c.string()
		_ = c.string()
	}
	return c.ok
}

func (c *contractDetailsWireCursor) complete() bool {
	if !c.ok || c.idx == len(c.fields) {
		return c.ok
	}
	return c.idx+1 == len(c.fields) && c.fields[c.idx] == ""
}
