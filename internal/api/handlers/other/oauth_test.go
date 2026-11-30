package other_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/thepeacockproject/Octopussy/internal/api/apitest"
	"github.com/thepeacockproject/Octopussy/internal/api/handlers/other"
	"github.com/thepeacockproject/Octopussy/internal/controller"
	"github.com/thepeacockproject/Octopussy/internal/epic"
)

// The exact body the game's Steam auth client sends.
const steamLoginBody = "grant_type=external_steam&steam_userid=0123&pId=&steam_appid=3768760&fsp=false&buildid=10236351&locale=US&rgn=en&gs=steam-prod_1"

// TestOAuthTokenWithoutContentType reproduces the original bug: the client does
// not send a Content-Type, so net/http's ParseForm would leave PostForm empty.
// The handler must still parse the body and issue a token.
func TestOAuthTokenWithoutContentType(t *testing.T) {
	c, _ := apitest.NewTestController(t)

	req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(steamLoginBody))
	// Deliberately NO Content-Type header.
	rr := httptest.NewRecorder()
	c.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rr.Code, rr.Body.String())
	}

	var resp other.OAuthTokenResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.AccessToken == "" {
		t.Error("access_token is empty")
	}
	if resp.TokenType != "bearer" {
		t.Errorf("token_type = %q, want bearer", resp.TokenType)
	}
}

// TestOAuthTokenWithContentType confirms the normal path still works when the
// proper form Content-Type is present.
func TestOAuthTokenWithContentType(t *testing.T) {
	c, _ := apitest.NewTestController(t)

	req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(steamLoginBody))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	c.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rr.Code, rr.Body.String())
	}
}

// TestOAuthTokenMissingFields verifies the error path rejects a body with no
// grant_type or external user id.
func TestOAuthTokenMissingFields(t *testing.T) {
	c, _ := apitest.NewTestController(t)

	req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader("foo=bar"))
	rr := httptest.NewRecorder()
	c.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
}

func TestOAuthTokenRejectsInvalidSteamUserId(t *testing.T) {
	c, _ := apitest.NewTestController(t)

	body := strings.Replace(steamLoginBody, "steam_userid=0123", "steam_userid=not-a-number", 1)
	req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(body))
	rr := httptest.NewRecorder()
	c.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
}

// TestOAuthTokenRejectsUnsupportedGrant checks that only the stores with a
// login path of their own are accepted, however complete the rest of the body.
func TestOAuthTokenRejectsUnsupportedGrant(t *testing.T) {
	c, _ := apitest.NewTestController(t)

	for _, body := range []string{
		"grant_type=external_apple&apple_userid=000000.0123456789abcdef0123456789abcdef.0000&gs=apple-prod_1",
		"grant_type=external_xbox&userid=0123&gs=xbox-prod_1",
		"steam_userid=0123&gs=steam-prod_1",
	} {
		rr := httptest.NewRecorder()
		c.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(body)))

		if rr.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400 for body %q", rr.Code, body)
		}
	}
}

// TestOAuthTokenSteamLoginClaims checks that the Steam path identifies the
// login by its Steam fields, and takes nothing from Epic's.
func TestOAuthTokenSteamLoginClaims(t *testing.T) {
	c, _ := apitest.NewTestController(t)

	// device_id is an Epic field; a Steam login that carries one ignores it.
	body := steamLoginBody + "&device_id=3801043134"
	rr := httptest.NewRecorder()
	c.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(body)))

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rr.Code, rr.Body.String())
	}
	var resp other.OAuthTokenResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	claims, err := c.JWT.Parse(resp.AccessToken)
	if err != nil {
		t.Fatalf("parse issued token: %v", err)
	}

	if claims.Platform != "steam" || claims.UserId != "0123" || claims.AuthMethod != "external_steam" {
		t.Errorf("claims = platform %q userid %q auth:method %q, want steam / 0123 / external_steam",
			claims.Platform, claims.UserId, claims.AuthMethod)
	}
	if claims.PIS != "3768760" {
		t.Errorf("pis = %q, want the Steam app id 3768760", claims.PIS)
	}
	if claims.EpicDevice != "" {
		t.Errorf("epic:dvi = %q, want it absent from a Steam token", claims.EpicDevice)
	}
	if claims.Subject == "" || claims.ClientId != claims.Subject || claims.UniqueName != claims.Subject {
		t.Errorf("sub %q, client_id %q and unique_name %q should all be the profile id",
			claims.Subject, claims.ClientId, claims.UniqueName)
	}
	if got := []string(claims.Audience); len(got) != 1 || got[0] != "steam-prod_1" {
		t.Errorf("aud = %v, want [steam-prod_1]", got)
	}
}

const testEpicId = "f00dfeedf00dfeedf00dfeedf00dfeed"

// epicToken builds an unsigned stand-in for the Epic token the game sends as
// access_token; the server only reads its claims.
func epicToken(t *testing.T, sub string) string {
	t.Helper()
	claims, err := json.Marshal(map[string]any{
		"sub": sub, "pfsid": epic.Namespace, "exp": time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return "eyJ0IjoiZXBpY19pZCJ9." + base64.RawURLEncoding.EncodeToString(claims) + ".c2ln"
}

// epicLoginBody mirrors the body the game's Epic auth client sends.
func epicLoginBody(epicId, token string) string {
	return "grant_type=external_epic&epic_userid=" + epicId + "&pId=&fsp=false&access_token=" + token +
		"&epic_api=15&device_id=3801043134&buildid=10837852&locale=en&rgn=en&gs=epic-prod_1"
}

// useFakeEpic points the controller at a stand-in ownership API that reports
// the given catalog items as owned.
func useFakeEpic(t *testing.T, c *controller.Controller, owned ...string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		type item struct {
			Namespace string `json:"namespace"`
			ItemId    string `json:"itemId"`
			Owned     bool   `json:"owned"`
		}
		items := []item{}
		for _, o := range owned {
			items = append(items, item{Namespace: epic.Namespace, ItemId: o, Owned: true})
		}
		json.NewEncoder(w).Encode(items)
	}))
	t.Cleanup(srv.Close)

	ev, err := epic.NewValidator(epic.Config{Method: epic.MethodEpic, APIURL: srv.URL})
	if err != nil {
		t.Fatalf("epic validator: %v", err)
	}
	c.Epic = ev
}

func TestOAuthTokenEpicLogin(t *testing.T) {
	c, _ := apitest.NewTestController(t)
	useFakeEpic(t, c, epic.Catalog[2], epic.Catalog[5])

	body := epicLoginBody(testEpicId, epicToken(t, testEpicId))
	rr := httptest.NewRecorder()
	c.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(body)))

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rr.Code, rr.Body.String())
	}
	var resp other.OAuthTokenResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// The issued token carries the same Epic claims as IOI's.
	claims, err := c.JWT.Parse(resp.AccessToken)
	if err != nil {
		t.Fatalf("parse issued token: %v", err)
	}
	if claims.Platform != "epic" || claims.UserId != testEpicId || claims.AuthMethod != "external_epic" {
		t.Errorf("claims = platform %q userid %q auth:method %q, want epic / %s / external_epic",
			claims.Platform, claims.UserId, claims.AuthMethod, testEpicId)
	}
	if claims.PIS != epic.Namespace {
		t.Errorf("pis = %q, want the Epic sandbox %s", claims.PIS, epic.Namespace)
	}
	if claims.EpicDevice != "3801043134" {
		t.Errorf("epic:dvi = %q, want 3801043134", claims.EpicDevice)
	}

	// What Epic reported as owned is stored against the Epic identity.
	stored, err := c.Persistence.GetEntitlements(context.Background(), "epic", testEpicId)
	if err != nil {
		t.Fatalf("get entitlements: %v", err)
	}
	want := []string{epic.Catalog[2], epic.Catalog[5]}
	slices.Sort(want)
	if !slices.Equal(stored, want) {
		t.Errorf("stored entitlements = %v, want %v", stored, want)
	}
}

// TestOAuthTokenEpicLoginUnverified checks that a login whose token belongs to
// a different Epic account still succeeds, but proves no entitlements.
func TestOAuthTokenEpicLoginUnverified(t *testing.T) {
	c, _ := apitest.NewTestController(t)
	useFakeEpic(t, c, epic.Catalog...)

	body := epicLoginBody(testEpicId, epicToken(t, strings.Repeat("a", 32)))
	rr := httptest.NewRecorder()
	c.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(body)))

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rr.Code, rr.Body.String())
	}
	stored, err := c.Persistence.GetEntitlements(context.Background(), "epic", testEpicId)
	if err != nil {
		t.Fatalf("get entitlements: %v", err)
	}
	if len(stored) != 0 {
		t.Errorf("stored entitlements = %v, want none", stored)
	}
}

func TestOAuthTokenRejectsInvalidEpicUserId(t *testing.T) {
	c, _ := apitest.NewTestController(t)

	body := epicLoginBody("not-an-epic-id", epicToken(t, testEpicId))
	rr := httptest.NewRecorder()
	c.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(body)))

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
}
