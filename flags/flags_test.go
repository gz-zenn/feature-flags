package flags

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// checkoutFlowConfig is the worked example from the article: on for
// staff, off for a denylisted customer, on for enterprise users in the
// EU, otherwise a 20% rollout.
var checkoutFlowConfig = FlagConfig{
	Key:          "new-checkout-flow",
	DefaultValue: false,
	Rules: []Rule{
		{Kind: "attribute_equals", Attr: "is_staff", Value: "true", Enabled: true},
		{Kind: "override", UserIDs: []string{"cust_9f21"}, Enabled: false},
		{
			Kind: "all_of",
			Conditions: []Condition{
				{Attr: "plan", Value: "enterprise"},
				{Attr: "region", Value: "eu-west-1"},
			},
			Enabled: true,
		},
		{Kind: "percentage", Percentage: 20, Enabled: true},
	},
}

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
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := checkoutFlowConfig.Evaluate(tc.ctx)
			if got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRolloutMonotonicity(t *testing.T) {
	// Ramping 0 -> 100 only ever adds users to the "on" group.
	const flag = "new-checkout-flow"
	users := []string{}
	for i := 0; i < 1000; i++ {
		users = append(users, "user_"+string(rune('a'+i%26))+string(rune('0'+i%10)))
	}
	var onAt10, onAt50 map[string]bool
	for _, p := range []int{10, 50, 100} {
		on := make(map[string]bool, len(users))
		for _, u := range users {
			on[u] = inRollout(flag, u, p)
		}
		if p == 10 {
			onAt10 = on
		}
		if p == 50 {
			onAt50 = on
		}
		// every user on at any lower percentage must remain on
		if onAt10 != nil {
			for u := range onAt10 {
				if onAt10[u] && !on[u] {
					t.Fatalf("user %s turned off when ramping to %d%%", u, p)
				}
			}
		}
	}
	if onAt50 == nil {
		t.Fatal("expected intermediate rollout set")
	}
	// users on at 50% must all be on at 100%
	for u := range onAt50 {
		if onAt50[u] && !inRollout(flag, u, 100) {
			t.Fatalf("user %s turned off at 100%%", u)
		}
	}
}

func TestRolloutEdges(t *testing.T) {
	if inRollout("any-flag", "some-user", 0) {
		t.Error("0% must never enable")
	}
	if !inRollout("any-flag", "some-user", 100) {
		t.Error("100% must always enable")
	}
	a := inRollout("flag-x", "user-x", 50)
	b := inRollout("flag-x", "user-x", 50)
	if a != b {
		t.Error("rollout must be deterministic per (flag, user)")
	}
}

func TestAttributeInRule(t *testing.T) {
	fc := FlagConfig{
		Key:          "beta-plans",
		DefaultValue: false,
		Rules: []Rule{
			{Kind: "attribute_in", Attr: "plan", Values: []string{"enterprise", "growth"}, Enabled: true},
		},
	}
	onCases := []string{"enterprise", "growth"}
	for _, plan := range onCases {
		if !fc.Evaluate(EvalContext{UserID: "u", Attrs: map[string]string{"plan": plan}}) {
			t.Errorf("plan %q should match attribute_in", plan)
		}
	}
	if fc.Evaluate(EvalContext{UserID: "u", Attrs: map[string]string{"plan": "free"}}) {
		t.Error("free plan must not match attribute_in")
	}
	if fc.Evaluate(EvalContext{UserID: "u", Attrs: map[string]string{}}) {
		t.Error("missing attr must not match")
	}
}

func TestAllOfEmptyConditions(t *testing.T) {
	// An all_of rule with no conditions vacuously matches.
	fc := FlagConfig{
		Key:          "empty-all-of",
		DefaultValue: false,
		Rules:        []Rule{{Kind: "all_of", Enabled: true}},
	}
	if !fc.Evaluate(EvalContext{UserID: "u"}) {
		t.Error("all_of with no conditions should match everyone")
	}
}

func TestJSONRoundTripWorkedConfig(t *testing.T) {
	raw := `{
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
	}`
	var fc FlagConfig
	if err := json.Unmarshal([]byte(raw), &fc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if fc.Key != "new-checkout-flow" || fc.Evaluate(EvalContext{UserID: "u1", Attrs: map[string]string{"is_staff": "true"}}) != true {
		t.Logf("%#v", fc)
		t.Fatal("evaluation of JSON-loaded config diverged from worked example")
	}
	// round-trip back to JSON preserves the semantic fields
	back, err := json.Marshal(fc)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var fc2 FlagConfig
	if err := json.Unmarshal(back, &fc2); err != nil {
		t.Fatalf("re-unmarshal: %v", err)
	}
	if fc2.Evaluate(EvalContext{UserID: "u2", Attrs: map[string]string{"plan": "enterprise", "region": "eu-west-1"}}) != true {
		t.Error("evaluation changed after JSON round trip")
	}
}

func TestJSONDarkModeGlobalBoolean(t *testing.T) {
	// dark-mode has no rules: a plain global boolean expressed in the
	// same schema, relying on DefaultValue.
	raw := `{"key": "dark-mode", "default_value": true, "rules": []}`
	var fc FlagConfig
	if err := json.Unmarshal([]byte(raw), &fc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !fc.Evaluate(EvalContext{UserID: "anyone", Attrs: map[string]string{}}) {
		t.Error("dark-mode with empty rules should return its default true")
	}
}

func TestFetchConfigs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{
			"flags": [
				{
					"key": "new-checkout-flow",
					"default_value": false,
					"rules": [
						{ "kind": "attribute_equals", "attr": "is_staff", "value": "true", "enabled": true },
						{ "kind": "percentage", "percentage": 20, "enabled": true }
					]
				},
				{ "key": "dark-mode", "default_value": true, "rules": [] }
			]
		}`))
	}))
	defer srv.Close()

	m, err := FetchConfigs(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(m) != 2 {
		t.Fatalf("got %d flags, want 2", len(m))
	}
	fc, ok := m["dark-mode"]
	if !ok || !fc.Evaluate(EvalContext{UserID: "x"}) {
		t.Error("dark-mode should be in the map and enabled")
	}
	checkout, ok := m["new-checkout-flow"]
	if !ok || !checkout.Evaluate(EvalContext{UserID: "u1", Attrs: map[string]string{"is_staff": "true"}}) {
		t.Error("new-checkout-flow should be enabled for staff")
	}
	if checkout.Evaluate(EvalContext{UserID: "u-x", Attrs: map[string]string{}}) != inRollout("new-checkout-flow", "u-x", 20) {
		t.Error("new-checkout-flow should fall through to the 20% rollout")
	}
}

func TestFetchConfigsError(t *testing.T) {
	if _, err := FetchConfigs(context.Background(), "http://127.0.0.1:1"); err == nil {
		t.Error("expected error fetching from a dead endpoint")
	}
}

func TestStoreIsEnabledFor(t *testing.T) {
	s := NewStore()
	s.ReplaceConfigs(map[string]FlagConfig{"new-checkout-flow": checkoutFlowConfig, "dark-mode": {Key: "dark-mode", DefaultValue: true}})

	if got := s.IsEnabledFor("unknown", EvalContext{UserID: "u"}); got {
		t.Error("unknown flags must default closed")
	}
	if !s.IsEnabledFor("dark-mode", EvalContext{UserID: "u"}) {
		t.Error("dark-mode should be on for everyone")
	}
	if !s.IsEnabledFor("new-checkout-flow", EvalContext{UserID: "u1", Attrs: map[string]string{"is_staff": "true"}}) {
		t.Error("staff should see new checkout")
	}
	if s.IsEnabledFor("new-checkout-flow", EvalContext{UserID: "cust_9f21", Attrs: map[string]string{"plan": "enterprise", "region": "eu-west-1"}}) {
		t.Error("denylisted customer should not see new checkout")
	}
}

func TestStoreConcurrency(t *testing.T) {
	s := NewStore()
	// two config snapshots that always disagree on a flipped flag
	on := map[string]FlagConfig{"flip": {Key: "flip", DefaultValue: true}}
	off := map[string]FlagConfig{"flip": {Key: "flip", DefaultValue: false}}
	go func() {
		for i := 0; i < 10000; i++ {
			s.ReplaceConfigs(on)
			s.ReplaceConfigs(off)
		}
	}()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100000; i++ {
				// must never panic or return a half-updated value
				_ = s.IsEnabledFor("flip", EvalContext{UserID: "u"})
			}
		}()
	}
	wg.Wait()
}

func TestPolling(t *testing.T) {
	var mu sync.Mutex
	fetches := 0
	fn := func() (map[string]FlagConfig, error) {
		mu.Lock()
		defer mu.Unlock()
		fetches++
		return map[string]FlagConfig{"poll-flag": {Key: "poll-flag", DefaultValue: fetches%2 == 0}}, nil
	}

	s := NewStore()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.StartPolling(ctx, fn, 5*time.Millisecond)

	// wait until we've seen at least one swap
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := fetches
		mu.Unlock()
		if n >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("polling never ran (fetches=%d)", n)
		}
		time.Sleep(2 * time.Millisecond)
	}

	// last state must always be one of the two valid snapshots
	if _, ok := s.configs.Load().(map[string]FlagConfig)["poll-flag"]; !ok {
		t.Fatal("poll-flag missing from store")
	}
	// an error in fetch must be swallowed and keep last known state
	fnErr := func() (map[string]FlagConfig, error) {
		return nil, errSend{} // sentinel
	}
	s2 := NewStore()
	s2.ReplaceConfigs(map[string]FlagConfig{"lost": {Key: "lost", DefaultValue: true}})
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	s2.StartPolling(ctx2, fnErr, 1*time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	if !s2.IsEnabledFor("lost", EvalContext{UserID: "u"}) {
		t.Error("erroring fetch must not wipe last known good state")
	}
}

type errSend struct{}

func (errSend) Error() string { return "sentinel fetch error" }

func TestStopPollingOnCancel(t *testing.T) {
	var mu sync.Mutex
	var fetches int
	fn := func() (map[string]FlagConfig, error) {
		mu.Lock()
		defer mu.Unlock()
		fetches++
		return map[string]FlagConfig{}, nil
	}
	s := NewStore()
	ctx, cancel := context.WithCancel(context.Background())
	s.StartPolling(ctx, fn, 1*time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	cancel()
	time.Sleep(30 * time.Millisecond)
	base := func() int { mu.Lock(); defer mu.Unlock(); return fetches }()
	time.Sleep(50 * time.Millisecond)
	after := func() int { mu.Lock(); defer mu.Unlock(); return fetches }()
	// At most one in-flight fetch may slip through the select when the
	// ticker and the cancel race; the goroutine must be torn down, so
	// the count cannot keep climbing over a sustained window.
	if after > base+1 {
		t.Errorf("fetch still running after cancel (fetches %d -> %d)", base, after)
	}
}
