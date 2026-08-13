// Package flags implements a real-time feature flag store with a
// context-aware rule engine (README: "Real-Time Feature Flags in Go").
package flags

import "hash/fnv"

// EvalContext bundles the facts about a single request that rule
// evaluation runs against.
type EvalContext struct {
	UserID string
	Attrs  map[string]string // e.g. "plan": "enterprise", "region": "eu-west-1"
}

// Condition is a single attribute check used by "all_of" rules. Every
// condition in the list must hold for the rule to match (AND).
type Condition struct {
	Attr  string `json:"attr"`
	Value string `json:"value"`
}

// Rule is one targeting rule, evaluated in priority order. Only the
// fields relevant to Kind need to be set; matching is pure, so rules
// can be served as JSON and unmarshaled into config.
type Rule struct {
	Kind       string      `json:"kind"` // "attribute_equals", "attribute_in", "all_of", "percentage", "override"
	Attr       string      `json:"attr,omitempty"`
	Value      string      `json:"value,omitempty"`
	Values     []string    `json:"values,omitempty"`
	Conditions []Condition `json:"conditions,omitempty"`
	Percentage int         `json:"percentage,omitempty"` // 0-100
	UserIDs    []string    `json:"user_ids,omitempty"`   // explicit allow/deny lists
	Enabled    bool        `json:"enabled"`              // the result if this rule matches
}

// FlagConfig is the targeting configuration for a single flag.
type FlagConfig struct {
	Key          string `json:"key"`
	DefaultValue bool   `json:"default_value"`
	Rules        []Rule `json:"rules"`
}

// Evaluate walks the rules in priority order and falls back to the
// default value if none match.
func (fc FlagConfig) Evaluate(ctx EvalContext) bool {
	for _, rule := range fc.Rules {
		if matched, result := rule.match(fc.Key, ctx); matched {
			return result
		}
	}
	return fc.DefaultValue
}

func (r Rule) match(flagKey string, ctx EvalContext) (matched bool, result bool) {
	switch r.Kind {
	case "override":
		for _, id := range r.UserIDs {
			if id == ctx.UserID {
				return true, r.Enabled
			}
		}

	case "attribute_equals":
		if ctx.Attrs[r.Attr] == r.Value {
			return true, r.Enabled
		}

	case "attribute_in":
		for _, v := range r.Values {
			if ctx.Attrs[r.Attr] == v {
				return true, r.Enabled
			}
		}

	case "all_of":
		for _, cond := range r.Conditions {
			if ctx.Attrs[cond.Attr] != cond.Value {
				return false, false // any mismatch means the whole rule doesn't match
			}
		}
		return true, r.Enabled

	case "percentage":
		if inRollout(flagKey, ctx.UserID, r.Percentage) {
			return true, r.Enabled
		}
	}

	return false, false
}

// inRollout is a deterministic per-user, per-flag bucket. Mixing the
// flag key into the hash keeps a user's bucket stable across unrelated
// flags, so ramping 10% -> 50% -> 100% only ever adds users to the
// "on" group.
func inRollout(flagKey, userID string, percentage int) bool {
	h := fnv.New32a()
	_, _ = h.Write([]byte(flagKey + ":" + userID))
	return int(h.Sum32()%100) < percentage
}
