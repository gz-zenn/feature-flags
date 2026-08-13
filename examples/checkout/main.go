// Command checkout is an end-to-end demo of the handler wiring from the
// article: a *flags.Store created once at startup and shared by every
// request, refreshed in the background by StartPolling, and checked
// inline in a handler.
//
// It also serves a tiny flag endpoint on :8099 (the "flag service")
// that the store polls every 200ms.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"featureflags/flags"
)

// Handler holds the shared flag store plus whatever other dependencies
// a real service would need (DB pool, logger, ...).
type Handler struct {
	Flags *flags.Store
}

func NewHandler(store *flags.Store) *Handler {
	return &Handler{Flags: store}
}

// evalContextFromRequest builds the evaluation context the way article
// section 3a does, from the resolved current user and request headers.
func evalContextFromRequest(r *http.Request) flags.EvalContext {
	user := currentUser(r)
	return flags.EvalContext{
		UserID: user.ID,
		Attrs: map[string]string{
			"plan":        user.Plan,
			"region":      user.Region,
			"is_staff":    strconv.FormatBool(user.IsStaff),
			"app_version": r.Header.Get("X-App-Version"),
		},
	}
}

type user struct {
	ID      string
	Plan    string
	Region  string
	IsStaff bool
}

// currentUser resolves auth however the service does. The demo wires
// it to query params so you can exercise the rules with curl.
func currentUser(r *http.Request) user {
	q := r.URL.Query()
	return user{
		ID:      q.Get("user"),
		Plan:    q.Get("plan"),
		Region:  q.Get("region"),
		IsStaff: q.Get("staff") == "1",
	}
}

func (h *Handler) Checkout(w http.ResponseWriter, r *http.Request) {
	ctx := evalContextFromRequest(r)
	if h.Flags.IsEnabledFor("new-checkout-flow", ctx) {
		h.newCheckout(w, r)
		return
	}
	h.legacyCheckout(w, r)
}

func (h *Handler) newCheckout(w http.ResponseWriter, _ *http.Request) {
	fmt.Fprintln(w, "served by NEW checkout flow")
}

func (h *Handler) legacyCheckout(w http.ResponseWriter, _ *http.Request) {
	fmt.Fprintln(w, "served by LEGACY checkout flow")
}

// startFlagService exposes the two-flag config from section 3e over
// HTTP so the store can poll it, like a hosted flag platform would.
func startFlagService() *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/flags", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"flags": []flags.FlagConfig{
				{
					Key:          "new-checkout-flow",
					DefaultValue: false,
					Rules: []flags.Rule{
						{Kind: "attribute_equals", Attr: "is_staff", Value: "true", Enabled: true},
						{Kind: "override", UserIDs: []string{"cust_9f21"}, Enabled: false},
						{Kind: "all_of", Conditions: []flags.Condition{
							{Attr: "plan", Value: "enterprise"},
							{Attr: "region", Value: "eu-west-1"},
						}, Enabled: true},
						{Kind: "percentage", Percentage: 20, Enabled: true},
					},
				},
				{Key: "dark-mode", DefaultValue: true},
			},
		})
	})
	srv := &http.Server{Addr: "127.0.0.1:8099", Handler: mux}
	go func() {
		log.Println("flag service listening on http://127.0.0.1:8099/flags")
		log.Fatal(srv.ListenAndServe())
	}()
	return srv
}

func main() {
	flagService := startFlagService()
	defer flagService.Close()

	const flagsURL = "http://127.0.0.1:8099/flags"
	store := flags.NewStore()
	store.StartPolling(
		context.Background(),
		func() (map[string]flags.FlagConfig, error) {
			return flags.FetchConfigs(context.Background(), flagsURL)
		},
		200*time.Millisecond,
	)

	h := NewHandler(store)

	mux := http.NewServeMux()
	mux.HandleFunc("/checkout", h.Checkout)

	addr := "127.0.0.1:8080"
	log.Printf("service listening on http://%s/checkout", addr)
	log.Println("try:", addr+"/checkout?user=u1&staff=1",
		addr+"/checkout?user=cust_9f21&plan=enterprise&region=eu-west-1",
		addr+"/checkout?user=u2&plan=enterprise&region=eu-west-1")
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
}
