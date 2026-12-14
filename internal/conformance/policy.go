package conformance

import (
	"fmt"
	"math"
	"strings"
	"time"
)

var commitmentActions = map[string]bool{
	"accept_deal":                 true,
	"complete_checkout":           true,
	"create_ap2_checkout_mandate": true,
	"place_order":                 true,
	"create_ap2_payment_mandate":  true,
}

type semanticResult struct {
	Valid       bool
	ReasonCodes []string
	Paths       []string
}

func validateMandateSemantics(mandate map[string]any, now time.Time) semanticResult {
	reasons := []string{}
	paths := []string{}

	if getString(mandate, "status") != "active" {
		reasons = append(reasons, "mandate_inactive")
		paths = append(paths, "$.status")
	}

	if expiresAt := getString(mandate, "expires_at"); expiresAt != "" {
		parsed, err := parseDateTime(expiresAt)
		if err != nil {
			reasons = append(reasons, "schema_invalid")
			paths = append(paths, "$.expires_at")
		} else if !parsed.After(now) {
			reasons = append(reasons, "mandate_expired")
			paths = append(paths, "$.expires_at")
		}
	}

	authority := getObj(mandate, "authority")
	if getString(authority, "mode") == "delegated" && !hasObjectiveBound(mandate) {
		reasons = append(reasons, "scope_violation")
		paths = append(paths, "$.authority")
	}

	return semanticResult{Valid: len(reasons) == 0, ReasonCodes: reasons, Paths: paths}
}

func evaluateAction(mandate map[string]any, action map[string]any, now time.Time, context map[string]any) map[string]any {
	if context == nil {
		context = map[string]any{}
	}
	deniedReasons := []string{}
	deniedPaths := []string{}
	escalationReasons := []string{}
	escalationPaths := []string{}

	mandateResult := validateMandateSemantics(mandate, now)
	if !mandateResult.Valid {
		deniedReasons = append(deniedReasons, mandateResult.ReasonCodes...)
		deniedPaths = append(deniedPaths, mandateResult.Paths...)
	}

	authority := getObj(mandate, "authority")
	actionType := getString(action, "type")
	permissions := stringSet(authority["permissions"])
	if !permissions[actionType] {
		deniedReasons = append(deniedReasons, "scope_violation")
		deniedPaths = append(deniedPaths, "$.authority.permissions")
	}

	prohibited := stringSet(authority["prohibited_actions"])
	if prohibited[actionType] {
		deniedReasons = append(deniedReasons, "scope_violation")
		deniedPaths = append(deniedPaths, "$.authority.prohibited_actions")
	}

	if actionType == "accept_deal" && prohibited["accept_deal_without_approval"] && !getBool(context, "approval") {
		escalationReasons = append(escalationReasons, "escalation_required")
		escalationPaths = append(escalationPaths, "$.authority.prohibited_actions")
	}

	evaluateAmount(mandate, action, context, now, &deniedReasons, &deniedPaths)
	evaluateDisclosures(mandate, action, context, &deniedReasons, &deniedPaths)
	evaluateEscalation(mandate, action, context, &escalationReasons, &escalationPaths)

	decision := "allowed"
	reasonCodes := []string{}
	paths := []string{}
	if len(deniedReasons) > 0 {
		decision = "denied"
		reasonCodes = stableUnique(deniedReasons)
		paths = stableUnique(deniedPaths)
	} else if len(escalationReasons) > 0 {
		decision = "requires_escalation"
		reasonCodes = stableUnique(escalationReasons)
		paths = stableUnique(escalationPaths)
	}

	version := getString(getObj(mandate, "aump"), "version")
	if version == "" {
		version = "0.1.0"
	}
	return map[string]any{
		"aump": map[string]any{
			"version": version,
			"type":    "action_evaluation_response",
		},
		"mandate_ref": map[string]any{
			"id":      getString(mandate, "id"),
			"version": version,
		},
		"decision":     decision,
		"reason_codes": reasonCodes,
		"paths":        paths,
		"summary":      summary(decision, reasonCodes),
	}
}

func hasObjectiveBound(mandate map[string]any) bool {
	authority := getObj(mandate, "authority")
	purpose := getObj(mandate, "purpose")
	return len(getObj(authority, "budget")) > 0 ||
		len(stringSlice(authority["prohibited_actions"])) > 0 ||
		len(stringSlice(purpose["allowed_categories"])) > 0 ||
		len(stringSlice(purpose["allowed_counterparties"])) > 0 ||
		len(stringSlice(purpose["excluded_counterparties"])) > 0
}

func evaluateAmount(mandate map[string]any, action map[string]any, context map[string]any, now time.Time, deniedReasons *[]string, deniedPaths *[]string) {
	amountRaw, ok := action["amount"].(map[string]any)
	if !ok {
		return
	}

	budgetRaw, ok := getObj(mandate, "authority")["budget"].(map[string]any)
	if !ok {
		*deniedReasons = append(*deniedReasons, "scope_violation")
		*deniedPaths = append(*deniedPaths, "$.authority.budget")
		return
	}
	deny := func(reason string, path string) {
		*deniedReasons = append(*deniedReasons, "hard_constraint_violation", reason)
		*deniedPaths = append(*deniedPaths, path)
	}

	currency := getString(budgetRaw, "currency")
	if getString(amountRaw, "currency") != currency {
		deny("currency_mismatch", "$.authority.budget.currency")
	}

	// The checked total cannot be lower than its own item and shipping parts.
	total := math.Max(minor(amountRaw, "total_minor"), minor(amountRaw, "item_minor")+minor(amountRaw, "shipping_minor"))
	maxTotal, hasMaxTotal := getFloat(budgetRaw, "max_total_minor")
	if hasMaxTotal && total > maxTotal {
		deny("price_above_budget", "$.authority.budget.max_total_minor")
	}

	for _, check := range [][3]string{
		{"item_minor", "max_item_minor", "item_above_budget"},
		{"shipping_minor", "max_shipping_minor", "shipping_above_budget"},
	} {
		value, hasValue := getFloat(amountRaw, check[0])
		limit, hasLimit := getFloat(budgetRaw, check[1])
		if hasValue && hasLimit && value > limit {
			deny(check[2], "$.authority.budget."+check[1])
		}
	}

	resetInterval := getString(budgetRaw, "reset_interval")
	if resetInterval == "" {
		return
	}
	anchor, err := parseDateTime(getString(mandate, "issued_at"))
	if err != nil {
		deny("schema_invalid", "$.issued_at")
		return
	}
	start, bounded := intervalStart(anchor, resetInterval, now)
	spent := 0.0
	history, _ := context["spending_history"].([]any)
	for index, raw := range history {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		at, err := parseDateTime(getString(entry, "at"))
		if err != nil {
			deny("schema_invalid", fmt.Sprintf("$.context.spending_history[%d].at", index))
			continue
		}
		if bounded && at.Before(start) {
			continue
		}
		if getString(entry, "currency") != currency {
			deny("currency_mismatch", fmt.Sprintf("$.context.spending_history[%d].currency", index))
			continue
		}
		spent += minor(entry, "total_minor")
	}
	if hasMaxTotal && total <= maxTotal && spent+total > maxTotal {
		deny("interval_budget_exceeded", "$.authority.budget.reset_interval")
	}
}

var intervalDays = map[string]int{"daily": 1, "weekly": 7, "biweekly": 14}
var intervalMonths = map[string]int{"monthly": 1, "quarterly": 3, "annually": 12}

// intervalStart returns the start of the budget interval containing now.
// bounded is false when the interval is the whole mandate lifetime.
func intervalStart(anchor time.Time, resetInterval string, now time.Time) (time.Time, bool) {
	if resetInterval == "never" {
		return time.Time{}, false
	}
	if !now.After(anchor) {
		return anchor, true
	}
	if days, ok := intervalDays[resetInterval]; ok {
		step := time.Duration(days) * 24 * time.Hour
		return anchor.Add(now.Sub(anchor) / step * step), true
	}
	step := intervalMonths[resetInterval]
	months := (now.Year()-anchor.Year())*12 + int(now.Month()) - int(anchor.Month())
	months -= months % step
	start := addMonths(anchor, months)
	if start.After(now) {
		start = addMonths(anchor, months-step)
	}
	return start, true
}

func addMonths(value time.Time, months int) time.Time {
	first := time.Date(value.Year(), value.Month()+time.Month(months), 1, value.Hour(), value.Minute(), value.Second(), value.Nanosecond(), time.UTC)
	lastDay := first.AddDate(0, 1, -1).Day()
	day := value.Day()
	if day > lastDay {
		day = lastDay
	}
	return first.AddDate(0, 0, day-1)
}

func minor(m map[string]any, key string) float64 {
	value, _ := getFloat(m, key)
	return value
}

func evaluateDisclosures(mandate map[string]any, action map[string]any, context map[string]any, deniedReasons *[]string, deniedPaths *[]string) {
	disclosures, ok := action["disclosures"].([]any)
	if !ok || len(disclosures) == 0 {
		return
	}

	policy := getObj(mandate, "disclosure")
	defaultPolicy := getString(policy, "default")
	if defaultPolicy == "" {
		defaultPolicy = "deny"
	}
	counterparty := getString(action, "counterparty")
	conditions := stringSet(context["conditions"])
	matches := func(key string, field string) bool {
		for _, rule := range disclosureRules(policy[key]) {
			if ruleApplies(rule, field, counterparty, conditions, key == "prohibited") {
				return true
			}
		}
		return false
	}

	for index, raw := range disclosures {
		disclosure, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		field := getString(disclosure, "field")
		shouldDeny := matches("prohibited", field) || isProtectedField(mandate, field) || (defaultPolicy == "deny" && !matches("allowed", field))
		if shouldDeny {
			*deniedReasons = append(*deniedReasons, "disclosure_denied")
			*deniedPaths = append(*deniedPaths, fmt.Sprintf("$.proposed_action.disclosures[%d].field", index))
		}
	}
}

// ruleApplies reports whether a disclosure rule covers this field, recipient and situation.
func ruleApplies(rule map[string]any, field string, counterparty string, conditions map[string]bool, prohibit bool) bool {
	if getString(rule, "field") != field {
		return false
	}
	scope := getString(rule, "counterparty_scope")
	// A scoped prohibition also covers an action that names no recipient.
	if scope != "" && scope != "*" && scope != counterparty && !(prohibit && counterparty == "") {
		return false
	}
	for _, condition := range stringSlice(rule["required_conditions"]) {
		if !conditions[condition] {
			return false
		}
	}
	return true
}

func disclosureRules(value any) []map[string]any {
	items, ok := value.([]any)
	if !ok {
		return nil
	}
	result := []map[string]any{}
	for _, item := range items {
		if rule, ok := item.(map[string]any); ok {
			result = append(result, rule)
		}
	}
	return result
}

func evaluateEscalation(mandate map[string]any, action map[string]any, context map[string]any, reasons *[]string, paths *[]string) {
	escalation := getObj(mandate, "escalation")
	required := stringSet(escalation["required_conditions"])
	active := stringSet(context["conditions"])
	for condition := range required {
		if active[condition] {
			*reasons = append(*reasons, "escalation_required")
			*paths = append(*paths, "$.escalation.required_conditions")
			break
		}
	}

	threshold, hasThreshold := getFloat(escalation, "confidence_threshold")
	confidence, hasConfidence := getFloat(context, "confidence")
	if hasThreshold && hasConfidence && confidence < threshold {
		*reasons = append(*reasons, "escalation_required", "confidence_below_threshold")
		*paths = append(*paths, "$.escalation.confidence_threshold")
	}

	authority := getObj(mandate, "authority")
	actionType := getString(action, "type")
	isCommitment := getBool(action, "commitment") || commitmentActions[actionType]
	if getString(authority, "mode") == "supervised" && isCommitment {
		*reasons = append(*reasons, "escalation_required")
		*paths = append(*paths, "$.authority.mode")
	}

	if getBool(authority, "requires_trusted_ui_for_commitment") && isCommitment && !getBool(context, "trusted_ui_approved") {
		*reasons = append(*reasons, "escalation_required")
		*paths = append(*paths, "$.authority.requires_trusted_ui_for_commitment")
	}
}

func isProtectedField(mandate map[string]any, field string) bool {
	if field == "" {
		return false
	}
	negotiation := getObj(mandate, "negotiation")
	for _, protected := range stringSlice(negotiation["protected_fields"]) {
		if field == protected || strings.HasSuffix(field, "."+protected) {
			return true
		}
	}
	return field == "preferences.private_notes" || strings.HasSuffix(field, ".private_notes")
}

func summary(decision string, reasonCodes []string) string {
	switch decision {
	case "allowed":
		return "The proposed action is allowed by the active mandate."
	case "requires_escalation":
		return "The proposed action requires trusted review before continuing."
	default:
		return "The proposed action is denied by mandate policy: " + strings.Join(reasonCodes, ", ")
	}
}
