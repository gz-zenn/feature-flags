# Real-Time Feature Flags in Go: How and Why

Shipping code and releasing features are two different events — and feature flags are what let you separate them. In a Go service, a well-built flagging system means you can turn a feature on for 5% of traffic, kill a buggy code path at 2am without a deploy, or run an A/B test — all while the binary keeps running. This article covers why real-time flag toggling matters and how to build it in Go, from a simple in-memory approach to a production-grade streaming setup. 

## Why Real-Time, Not Just Config-at-Startup

Plenty of Go apps already read flags from an environment variable or a config file at boot. That's a feature flag in name only — changing it still means a redeploy or at least a restart. Real-time flagging solves problems static config can't:

- **Instant kill switches.** A bad feature is causing errors in production. You need it off *now*, not after a 10-minute CI/CD pipeline.
- **Progressive rollouts.** Enable a feature for 1% of users, watch metrics, ramp to 10%, then 100% — without touching the binary.
- **Targeting.** Turn a feature on for internal staff, beta users, or a specific customer, based on request context.
- **Experimentation.** A/B tests need flag state that can change between deploys and be tied to analytics.
- **Decoupling deploys from releases.** You can merge and deploy code continuously while keeping the feature dark until it's ready — reducing the size and risk of each release.

The "real-time" part matters because a restart-based approach adds latency and risk exactly when you need speed most — during an incident.

## The Core Architecture

At a high level, real-time flagging in Go comes down to three pieces:

1. **A flag store** — something that knows the current state of every flag (in memory, for speed).
2. **A sync mechanism** — how that store learns about changes without a restart (polling, streaming, or pub/sub).
3. **An evaluation API** — how your application code asks "is this flag on, for this user/request?"

Because Go is compiled and long-running, the store lives in process memory and gets refreshed in the background — your request-handling goroutines never block on a network call to check a flag.

## Step 1: A Thread-Safe In-Memory Store

Requests come in concurrently, so the flag store needs to be safe for concurrent reads while being updated in the background. `sync.RWMutex` or `atomic.Value` both work well; `atomic.Value` is a good fit because updates are wholesale swaps of an immutable map.

```go
package flags

import "sync/atomic"

type Store struct {
    flags atomic.Value // holds map[string]bool
}

func NewStore() *Store {
    s := &Store{}
    s.flags.Store(map[string]bool{})
    return s
}

func (s *Store) IsEnabled(key string) bool {
    m := s.flags.Load().(map[string]bool)
    return m[key]
}

func (s *Store) Replace(newFlags map[string]bool) {
    s.flags.Store(newFlags)
}
```

Reads (`IsEnabled`) are lock-free and cheap — safe to call on every request. Updates (`Replace`) swap in a brand-new map atomically, so readers never see a half-updated state.

## Step 2: Getting Updates Without a Restart

There are three common ways to keep the store fresh:

**Polling.** A goroutine periodically fetches the latest flag state from a source (a file, a database, an HTTP endpoint) and calls `Replace`.

```go
func (s *Store) StartPolling(ctx context.Context, fetch func() (map[string]bool, error), interval time.Duration) {
    ticker := time.NewTicker(interval)
    go func() {
        defer ticker.Stop()
        for {
            select {
            case <-ctx.Done():
                return
            case <-ticker.C:
                if m, err := fetch(); err == nil {
                    s.Replace(m)
                }
            }
        }
    }()
}
```

Simple and robust, but there's a delay equal to your poll interval (usually 5–30 seconds).

**Streaming (SSE/WebSocket/gRPC streams).** A flag service pushes changes the moment they happen. This gets you sub-second propagation — most commercial flag platforms (LaunchDarkly, Split, Flagsmith) work this way, and their Go SDKs handle the streaming connection, reconnection, and fallback-to-polling for you.

**Pub/Sub (Redis, NATS, Kafka).** If you're self-hosting, publish a message whenever a flag changes and have every service instance subscribe and update its local store. This scales well across many instances without a fan-out problem.

A good implementation combines these: stream when possible, fall back to polling if the stream drops, and always keep the *last known good* state in memory so a network blip doesn't disable every flag.

## Step 3: Evaluating Flags with Context

Simple booleans are enough for kill switches, but targeting and rollouts need context — user ID, plan tier, region, etc. This is usually where flags stop being just `map[string]bool` and become rule-based. Below is a progression from "just a bool" to a small rule engine, with worked examples at each stage.

### 3a. The context object

Every evaluation needs a bundle of facts about the current request. Keep it a plain struct so it's cheap to build per-request and easy to extend:

```go
type EvalContext struct {
    UserID string
    Attrs  map[string]string // e.g. "plan": "enterprise", "region": "eu-west-1"
}
```

Example construction in an HTTP middleware:

```go
func evalContextFromRequest(r *http.Request) flags.EvalContext {
    user := currentUser(r) // however you resolve auth
    return flags.EvalContext{
        UserID: user.ID,
        Attrs: map[string]string{
            "plan":      user.Plan,
            "region":    user.Region,
            "is_staff":  strconv.FormatBool(user.IsStaff),
            "app_version": r.Header.Get("X-App-Version"),
        },
    }
}
```

### 3b. Rule types

A flag's targeting config is usually a small set of composable rule types, evaluated in order until one matches:

```go
type Condition struct {
	Attr  string // e.g. "region"
	Value string // e.g. "eu-west-1"
}

type Rule struct {
	Kind       string      // "attribute_equals", "attribute_in", "all_of", "percentage", "override"
	Attr       string      // for attribute rules, e.g. "plan"
	Value      string      // for attribute_equals
	Values     []string    // for attribute_in
	Conditions []Condition // for all_of — every condition must match (AND)
	Percentage int         // for percentage rollout, 0-100
	UserIDs    []string    // for explicit overrides (allow/deny lists)
	Enabled    bool        // the result if this rule matches
}

type FlagConfig struct {
	Key          string
	DefaultValue bool
	Rules        []Rule
}
```

`attribute_equals` and `attribute_in` match on a single attribute. Real targeting rules are often compound — "enterprise plan **and** EU region" — which is what `all_of` is for: it only matches if every condition in the list is true.

Matching walks the rules in priority order and falls back to the default:

```go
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
        return false, false

    case "attribute_equals":
        if ctx.Attrs[r.Attr] == r.Value {
            return true, r.Enabled
        }
        return false, false

    case "attribute_in":
        for _, v := range r.Values {
            if ctx.Attrs[r.Attr] == v {
                return true, r.Enabled
            }
        }
        return false, false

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
        return false, false

    default:
        return false, false
    }
}
```

### 3c. Consistent percentage rollouts

For a rollout to feel stable to users (no flickering between on/off across requests), bucket assignment must be deterministic per user *and* per flag — otherwise the same user could land in the "on" bucket for one flag and get inconsistent treatment across unrelated flags that happen to hash similarly. Mix the flag key into the hash, not just the user ID:

```go
func inRollout(flagKey, userID string, percentage int) bool {
    h := fnv.New32a()
    h.Write([]byte(flagKey + ":" + userID))
    return int(h.Sum32()%100) < percentage
}
```

With this, ramping a flag from 10% → 50% → 100% only ever *adds* users to the "on" group — it never removes anyone who was already seeing the feature, because their bucket number doesn't change.

### 3d. Worked example: a full targeting config

Say you want `"new-checkout-flow"` to: always be on for internal staff, always off for a specific customer who reported a bug, on for enterprise-plan users in the EU, and otherwise a 20% rollout to everyone else.

```go
config := FlagConfig{
	Key:          "new-checkout-flow",
	DefaultValue: false,
	Rules: []Rule{
		Rule{Kind: "attribute_equals", Attr: "is_staff", Value: "true", Enabled: true},
		Rule{Kind: "override", UserIDs: []string{"cust_9f21"}, Enabled: false},
		Rule{
			Kind: "all_of",
			Conditions: []Condition{
				Condition{Attr: "plan", Value: "enterprise"},
				Condition{Attr: "region", Value: "eu-west-1"},
			},
			Enabled: true,
		},
		Rule{Kind: "percentage", Percentage: 20, Enabled: true},
	},
}
```

(`go vet`/`gofmt` would normally flag the repeated `Rule{`/`Condition{` type names inside a `[]Rule{...}`/`[]Condition{...}` literal as redundant and strip them — Go allows eliding the element type when it's already implied by the slice type. Both forms compile to the same thing; the explicit version above is just easier to read at a glance.)

```go
// Staff member -> true (first rule matches)
config.Evaluate(EvalContext{UserID: "u1", Attrs: map[string]string{"is_staff": "true"}})

// The flagged customer -> false, even though they're enterprise (override wins because it's checked first)
config.Evaluate(EvalContext{UserID: "cust_9f21", Attrs: map[string]string{"plan": "enterprise", "region": "eu-west-1"}})

// Enterprise user in the EU, not staff -> true (all_of rule matches: both conditions hold)
config.Evaluate(EvalContext{UserID: "u2", Attrs: map[string]string{"plan": "enterprise", "region": "eu-west-1"}})

// Enterprise user OUTSIDE the EU -> the all_of rule does NOT match (region fails),
// so evaluation falls through to the percentage rule instead
config.Evaluate(EvalContext{UserID: "u6", Attrs: map[string]string{"plan": "enterprise", "region": "us-east-1"}})

// Everyone else -> true for ~20% of user IDs, false for the rest, consistently
config.Evaluate(EvalContext{UserID: "u3", Attrs: map[string]string{"plan": "free"}})
```

Rule order is part of the config, not an implementation detail — put overrides and kill-switch-style rules first, broad rollouts last, exactly as in the example above. Note the difference between `attribute_equals` (single condition) and `all_of` (every condition must hold) — an enterprise customer outside the EU is *not* covered by the third rule and instead rolls the dice with the general 20% rollout, which is exactly what "enterprise-plan users in the EU" implies but a single `attribute_equals` rule on `plan` alone would have missed.

### 3e. The config as data: JSON over the wire

In practice, `FlagConfig` isn't hand-written Go — it's fetched from a flag service or config store as JSON, unmarshaled once, and swapped into the atomic store. Add JSON tags and this is what the same `"new-checkout-flow"` config looks like as data:

```go
type Condition struct {
    Attr  string `json:"attr"`
    Value string `json:"value"`
}

type Rule struct {
    Kind       string      `json:"kind"`
    Attr       string      `json:"attr,omitempty"`
    Value      string      `json:"value,omitempty"`
    Values     []string    `json:"values,omitempty"`
    Conditions []Condition `json:"conditions,omitempty"`
    Percentage int         `json:"percentage,omitempty"`
    UserIDs    []string    `json:"user_ids,omitempty"`
    Enabled    bool        `json:"enabled"`
}

type FlagConfig struct {
    Key          string `json:"key"`
    DefaultValue bool   `json:"default_value"`
    Rules        []Rule `json:"rules"`
}
```

```json
{
  "key": "new-checkout-flow",
  "default_value": false,
  "rules": [
    { "kind": "attribute_equals", "attr": "is_staff", "value": "true", "enabled": true },
    { "kind": "override", "user_ids": ["cust_9f21"], "enabled": false },
    {
      "kind": "all_of",
      "conditions": [
        { "attr": "plan", "value": "enterprise" },
        { "attr": "region", "value": "eu-west-1" }
      ],
      "enabled": true
    },
    { "kind": "percentage", "percentage": 20, "enabled": true }
  ]
}
```

A typical polling `fetch` implementation just unmarshals a top-level map of these:

```go
func FetchConfigs(ctx context.Context, url string) (map[string]FlagConfig, error) {
    req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
    if err != nil {
        return nil, err
    }
    resp, err := http.DefaultClient.Do(req)
    if err != nil {
        return nil, err
    }
    defer resp.Body.Close()

    var payload struct {
        Flags []FlagConfig `json:"flags"`
    }
    if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
        return nil, err
    }

    out := make(map[string]FlagConfig, len(payload.Flags))
    for _, fc := range payload.Flags {
        out[fc.Key] = fc
    }
    return out, nil
}
```

The endpoint's response, with two flags configured:

```json
{
  "flags": [
    {
      "key": "new-checkout-flow",
      "default_value": false,
      "rules": [
        { "kind": "attribute_equals", "attr": "is_staff", "value": "true", "enabled": true },
        { "kind": "override", "user_ids": ["cust_9f21"], "enabled": false },
        {
          "kind": "all_of",
          "conditions": [
            { "attr": "plan", "value": "enterprise" },
            { "attr": "region", "value": "eu-west-1" }
          ],
          "enabled": true
        },
        { "kind": "percentage", "percentage": 20, "enabled": true }
      ]
    },
    {
      "key": "dark-mode",
      "default_value": true,
      "rules": []
    }
  ]
}
```

`dark-mode` has no rules at all — it's a plain global boolean (`true` for everyone) expressed in the same schema, which is why keeping `DefaultValue` as a fallback matters: not every flag needs targeting.

### 3f. Sample evaluations against real data

Given the `"new-checkout-flow"` config above, here's how a batch of real-looking request contexts resolves. This is the kind of table worth keeping in a unit test as table-driven test cases:

| User ID | Attrs | Rule matched | Result |
|---|---|---|---|
| `u1` | `{"is_staff": "true", "plan": "free"}` | rule 1 (`is_staff`) | `true` |
| `cust_9f21` | `{"plan": "enterprise", "region": "eu-west-1"}` | rule 2 (`override`) | `false` |
| `u2` | `{"plan": "enterprise", "region": "eu-west-1"}` | rule 3 (`all_of`: plan + region) | `true` |
| `u6` | `{"plan": "enterprise", "region": "us-east-1"}` | none of rules 1–3 match (region fails) → rule 4 (`percentage`), bucket 12 | `true` |
| `u3` | `{"plan": "free"}` | rule 4 (`percentage`), bucket 55 | `false` |
| `u4` | `{"plan": "free"}` | rule 4 (`percentage`), bucket 50 | `false` |
| `u5` | `{}` (no attrs at all) | rule 4 (`percentage`), bucket 69 | `false` |

As a Go table-driven test:

```go
func TestNewCheckoutFlow(t *testing.T) {
    cases := []struct {
        name string
        ctx  EvalContext
        want bool
    }{
        {"staff always on", EvalContext{UserID: "u1", Attrs: map[string]string{"is_staff": "true"}}, true},
        {"denylisted customer", EvalContext{UserID: "cust_9f21", Attrs: map[string]string{"plan": "enterprise", "region": "eu-west-1"}}, false},
        {"enterprise plan, EU", EvalContext{UserID: "u2", Attrs: map[string]string{"plan": "enterprise", "region": "eu-west-1"}}, true},
        {"enterprise plan, non-EU falls to rollout", EvalContext{UserID: "u6", Attrs: map[string]string{"plan": "enterprise", "region": "us-east-1"}}, inRollout("new-checkout-flow", "u6", 20)},
        {"free plan, no attrs", EvalContext{UserID: "u5", Attrs: map[string]string{}}, inRollout("new-checkout-flow", "u5", 20)},
    }
    for _, tc := range cases {
        t.Run(tc.name, func(t *testing.T) {
            got := checkoutFlowConfig.Evaluate(tc.ctx)
            if got != tc.want {
                t.Errorf("got %v, want %v", got, tc.want)
            }
        })
    }
}
```

Because `inRollout` is a pure function of `(flagKey, userID, percentage)`, the percentage-rollout test case can compute its own expectation instead of hardcoding a bucket number — so the test stays correct even if the hash implementation changes.

### 3g. Wiring it into the store

Swap `FlagConfig` maps the same atomic way as the simple boolean store from Step 1:

```go
import (
    "context"
    "sync/atomic"
    "time"
)

type Store struct {
    configs atomic.Value // holds map[string]FlagConfig
}

func (s *Store) IsEnabledFor(key string, ctx EvalContext) bool {
    m := s.configs.Load().(map[string]FlagConfig)
    fc, ok := m[key]
    if !ok {
        return false // unknown flags default closed
    }
    return fc.Evaluate(ctx)
}

func (s *Store) ReplaceConfigs(newConfigs map[string]FlagConfig) {
    s.configs.Store(newConfigs)
}

// StartPolling is the same refresh loop from Step 2, now feeding
// FlagConfig structs into the store instead of plain booleans.
func (s *Store) StartPolling(ctx context.Context, fetch func() (map[string]FlagConfig, error), interval time.Duration) {
    ticker := time.NewTicker(interval)
    go func() {
        defer ticker.Stop()
        for {
            select {
            case <-ctx.Done():
                return
            case <-ticker.C:
                if m, err := fetch(); err == nil {
                    s.ReplaceConfigs(m)
                }
            }
        }
    }()
}
```

This is the same pattern your sync mechanism (polling, streaming, or pub/sub from Step 2) feeds into — only now it's pushing `FlagConfig` structs instead of plain booleans, and `Evaluate` runs in-process with no network call on the hot path.

## Using Flags in Handlers

Once the store exists, using it is simple — inject it (via a struct field or dependency injection) and check it inline. `h.Flags` in the snippet below isn't magic; it's just a field on your own `Handler` struct that holds a reference to the `*flags.Store` from Step 1/3g, set once at startup:

```go
package main

import "yourmodule/flags"

type Handler struct {
	Flags *flags.Store
	// ...other dependencies, e.g. a DB pool, logger, etc.
}

func NewHandler(store *flags.Store) *Handler {
	return &Handler{Flags: store}
}
```

Wired up in `main()` (or wherever you build your router), alongside starting the sync loop from Step 2:

```go
func main() {
	store := flags.NewStore()

	// refresh the store from the flag service every 15 seconds
	const flagsConfigURL = "https://flags.example.com/api/v1/flags"
	store.StartPolling(
		context.Background(),
		func() (map[string]flags.FlagConfig, error) {
			return flags.FetchConfigs(context.Background(), flagsConfigURL)
		},
		15*time.Second,
	)

	h := NewHandler(store)

	mux := http.NewServeMux()
	mux.HandleFunc("/checkout", h.Checkout)
	http.ListenAndServe(":8080", mux)
}
```

With `Flags` populated, the handler method can call it directly:

```go
func (h *Handler) Checkout(w http.ResponseWriter, r *http.Request) {
	ctx := flags.EvalContext{UserID: currentUserID(r)}
	if h.Flags.IsEnabledFor("new-checkout-flow", ctx) {
		h.newCheckout(w, r)
		return
	}
	h.legacyCheckout(w, r)
}
```

The important part is that `*flags.Store` is created once and shared — every request handler reads from the same in-memory store that the background sync goroutine is updating, so there's exactly one flag store per process, not one per request.

## Build vs. Buy

You can build the above in an afternoon for simple on/off switches. Reach for a managed service (LaunchDarkly, Flagsmith, Unleash, GrowthBook, Statsig, or a self-hosted Unleash/Flagsmith instance) when you need:

- A UI for non-engineers to toggle flags
- Audit logs of who changed what, when
- Sophisticated targeting rules and experimentation/analytics integration
- Multi-service, multi-region propagation at scale

Most of these ship official Go SDKs that already implement the streaming-store pattern above, so "build vs. buy" is really "build the store yourself vs. let the SDK manage it" — the application-level pattern (inject a store, call `IsEnabled` in handlers) stays the same either way.

## Operational Tips

- **Fail open or closed, deliberately.** Decide per-flag whether "can't reach the flag service" should default to on or off — don't leave it to chance.
- **Cache the last known state to disk or a local file** so a fresh instance boot during an outage doesn't start with everything disabled.
- **Emit metrics on flag evaluation** (which flags, which values, how often) — this is what makes rollouts observable.
- **Clean up stale flags.** A flag that's been at 100% for six months is dead code with extra steps; remove it and the branch it guards.

## Wrapping Up

Real-time feature flags turn deploys into a low-stakes, continuous process and releases into a controlled, reversible one. In Go, the pattern is straightforward: an atomically-swapped in-memory store, a background sync loop (poll, stream, or pub/sub), and a context-aware evaluation function that your handlers call inline. Whether you build this from scratch or adopt an SDK, the underlying architecture is the same — and it's a small amount of code for a large amount of operational safety.

The compilable versions of every snippet above ship in this repository: the `flags` package (store, rule engine, polling, and HTTP fetch), the worked example as a real table-driven test in `flags/flags_test.go`, and two runnable commands. `examples/step1` is the Step 1 boolean store with a polling goroutine; `examples/checkout` wires the full pattern into an HTTP handler behind a polled flag service. Verify everything with `go vet ./... && go test -race ./...`.

