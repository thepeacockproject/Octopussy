package epic

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testEpicId = "0123456789abcdef0123456789abcdef"

type tokenSpec struct {
	sub     string
	sandbox string
	expiry  time.Time
}

func defaultSpec() tokenSpec {
	return tokenSpec{sub: testEpicId, sandbox: Namespace, expiry: time.Now().Add(time.Hour)}
}

func buildToken(t *testing.T, s tokenSpec) string {
	t.Helper()
	enc := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	header := enc(map[string]string{"t": "epic_id", "alg": "RS256"})
	claims := enc(map[string]any{"sub": s.sub, "pfsid": s.sandbox, "exp": s.expiry.Unix()})
	return header + "." + claims + ".c2ln"
}

// fakeEpic serves the ownership endpoint, reporting the given items as owned.
// calls counts the requests it receives.
func fakeEpic(t *testing.T, wantToken string, owned ...string) (v *Validator, calls *atomic.Int32) {
	t.Helper()
	calls = &atomic.Int32{}
	isOwned := map[string]bool{}
	for _, o := range owned {
		isOwned[o] = true
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if want := "/epic/ecom/v1/platforms/EPIC/identities/" + testEpicId + "/ownership"; r.URL.Path != want {
			t.Errorf("path = %s, want %s", r.URL.Path, want)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+wantToken {
			t.Errorf("Authorization = %q, want the player's token as a bearer", got)
		}

		asked := r.URL.Query()["nsCatalogItemId"]
		if len(asked) != len(Catalog) {
			t.Errorf("asked about %d items, want %d", len(asked), len(Catalog))
		}
		items := []ownershipItem{}
		for _, a := range asked {
			ns, item, ok := strings.Cut(a, ":")
			if !ok || ns != Namespace {
				t.Errorf("nsCatalogItemId = %q, want %s:<item>", a, Namespace)
			}
			items = append(items, ownershipItem{Namespace: ns, ItemId: item, Owned: isOwned[item]})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(items)
	}))
	t.Cleanup(srv.Close)

	v, err := NewValidator(Config{Method: MethodEpic, APIURL: srv.URL})
	if err != nil {
		t.Fatalf("validator: %v", err)
	}
	return v, calls
}

func TestEntitlementsReturnsOwnedItems(t *testing.T) {
	token := buildToken(t, defaultSpec())
	v, calls := fakeEpic(t, token, Catalog[0], Catalog[3])

	got, err := v.Entitlements(context.Background(), token, testEpicId)
	if err != nil {
		t.Fatalf("Entitlements: %v", err)
	}
	if want := Catalog[0] + "," + Catalog[3]; strings.Join(got, ",") != want {
		t.Errorf("entitlements = %v, want %s", got, want)
	}
	if calls.Load() != 1 {
		t.Errorf("epic calls = %d, want 1", calls.Load())
	}
}

// TestEntitlementsStripsLauncherPrefix covers the "eg1~" prefix older Epic
// tokens carry, which is not part of the JWT.
func TestEntitlementsStripsLauncherPrefix(t *testing.T) {
	token := buildToken(t, defaultSpec())
	v, _ := fakeEpic(t, token, Catalog[1])

	got, err := v.Entitlements(context.Background(), "eg1~"+token, testEpicId)
	if err != nil {
		t.Fatalf("Entitlements: %v", err)
	}
	if len(got) != 1 || got[0] != Catalog[1] {
		t.Errorf("entitlements = %v, want [%s]", got, Catalog[1])
	}
}

func TestEntitlementsRejectsBeforeCallingEpic(t *testing.T) {
	expired := defaultSpec()
	expired.expiry = time.Now().Add(-time.Minute)
	otherUser := defaultSpec()
	otherUser.sub = strings.Repeat("f", 32)
	otherGame := defaultSpec()
	otherGame.sandbox = strings.Repeat("a", 32)

	cases := []struct {
		name   string
		token  string
		epicId string
	}{
		{"no token", "", testEpicId},
		{"not a jwt", "garbage", testEpicId},
		{"bad user id", buildToken(t, defaultSpec()), "../../" + testEpicId},
		{"token for another account", buildToken(t, otherUser), testEpicId},
		{"token for another game", buildToken(t, otherGame), testEpicId},
		{"expired token", buildToken(t, expired), testEpicId},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, calls := fakeEpic(t, tc.token)
			if _, err := v.Entitlements(context.Background(), tc.token, tc.epicId); err == nil {
				t.Fatal("Entitlements succeeded, want an error")
			}
			if calls.Load() != 0 {
				t.Errorf("epic calls = %d, want 0", calls.Load())
			}
		})
	}
}

// TestEntitlementsIgnoresUnexpectedItems checks that only owned Catalog items
// in our namespace are trusted, whatever else the response contains.
func TestEntitlementsIgnoresUnexpectedItems(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode([]ownershipItem{
			{Namespace: Namespace, ItemId: Catalog[0], Owned: true},
			{Namespace: Namespace, ItemId: Catalog[0], Owned: true},
			{Namespace: Namespace, ItemId: Catalog[1], Owned: false},
			{Namespace: "another-namespace", ItemId: Catalog[2], Owned: true},
			{Namespace: Namespace, ItemId: "not-in-the-catalog", Owned: true},
		})
	}))
	t.Cleanup(srv.Close)
	v, err := NewValidator(Config{APIURL: srv.URL})
	if err != nil {
		t.Fatalf("validator: %v", err)
	}

	got, err := v.Entitlements(context.Background(), buildToken(t, defaultSpec()), testEpicId)
	if err != nil {
		t.Fatalf("Entitlements: %v", err)
	}
	if len(got) != 1 || got[0] != Catalog[0] {
		t.Errorf("entitlements = %v, want [%s]", got, Catalog[0])
	}
}

func TestEntitlementsReportsEpicRejection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"errorCode":"errors.com.epicgames.common.oauth.invalid_token","errorMessage":"nope"}`))
	}))
	t.Cleanup(srv.Close)
	v, err := NewValidator(Config{APIURL: srv.URL})
	if err != nil {
		t.Fatalf("validator: %v", err)
	}

	_, err = v.Entitlements(context.Background(), buildToken(t, defaultSpec()), testEpicId)
	if err == nil || !strings.Contains(err.Error(), "invalid_token") {
		t.Fatalf("err = %v, want Epic's error code", err)
	}
}

func TestMethodNone(t *testing.T) {
	v, err := NewValidator(Config{Method: MethodNone})
	if err != nil {
		t.Fatalf("validator: %v", err)
	}
	if _, err := v.Entitlements(context.Background(), "x", testEpicId); !errors.Is(err, ErrDisabled) {
		t.Errorf("err = %v, want ErrDisabled", err)
	}
	if got := v.Fallback(); len(got) != len(Catalog) {
		t.Errorf("fallback has %d items, want the whole catalog (%d)", len(got), len(Catalog))
	}
}

func TestFallbackIsEmptyWhenVerifying(t *testing.T) {
	v, err := NewValidator(Config{})
	if err != nil {
		t.Fatalf("validator: %v", err)
	}
	if v.Method() != MethodEpic {
		t.Errorf("default method = %s, want %s", v.Method(), MethodEpic)
	}
	if got := v.Fallback(); got == nil || len(got) != 0 {
		t.Errorf("fallback = %v, want non-nil empty", got)
	}
}

func TestNewValidatorRejectsBadConfig(t *testing.T) {
	if _, err := NewValidator(Config{Method: "BOGUS"}); err == nil {
		t.Error("unknown method accepted")
	}
	if _, err := NewValidator(Config{APIURL: "not a url"}); err == nil {
		t.Error("invalid API URL accepted")
	}
}

func TestCatalogIsUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, item := range Catalog {
		if !ValidUserId(item) { // catalog ids share the 32-hex shape
			t.Errorf("catalog item %q is not a 32-char hex id", item)
		}
		if seen[item] {
			t.Errorf("catalog item %q is listed twice", item)
		}
		seen[item] = true
	}
}
