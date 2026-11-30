// Package epic verifies Epic Games Store ownership. Like Peacock's
// getEpicEntitlements, it asks Epic's ecom API which catalog items the player
// owns, authenticating with the player's own Epic token from the login.
package epic

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Namespace is the game's Epic sandbox id. It is also the issuer the game
// passes to config discovery and the "pis" claim on IOI's own tokens.
const Namespace = "c60b32377bf045b090579bff9b3df412"

var Catalog = []string{
	"03dda934ee5c459d8367c6dc556068bb", "0a669f9008814749ae381fbdfa74df54",
	"143943f19564474b9fcc34095d8031e4", "1f2da6208286423a8341824297a66754",
	"20923a0a68f2455292383e8b08a4e758", "2b8f32e63c334c3bb416fe41505f31a6",
	"4a2d5c5e4c9d455f8c99baedfed9da98", "4c3f5282696d4a528e0db1712df3b1ff",
	"63d946a04bd049d28be9a402a38b3d52", "6501d92ef89d49db9135b352fe74e977",
	"7c25f81ac9f848b3adb2344dd3ec6d21", "7e256cb74f464c2fba3da927a1805939",
	"8660bbbc9e01437ea208f5932516e913", "8a664f734df741d893eba679095cfadc",
	"8c3d44f8ceb34448b9e246d5d06036c2", "927b8285b52b4a7bbd8f41e88ede48a7",
	"9657177dd56b491480b373c511af29c5", "a797db6d74934efe9487e849546631b1",
	"c2c6ba76078a4db0952718991081cd14", "cd6883849ac7402ea0e2aa6a1fc9280e",
	"d24d2d7fd5ae4613ba78e5d0b5006d2d", "dd9db79f1b1a4fc3a7f7bf681ef3a897",
	"e56f595356794460aaa77b3bf66ea103", "fd73837be33a45d3af70d1fb1b471537",
}

// Method selects how Epic ownership is verified.
type Method string

const (
	// MethodEpic queries Epic's ecom ownership API with the player's token.
	MethodEpic Method = "EPIC"
	// MethodNone skips verification and grants everyone the Catalog. Tests only.
	MethodNone Method = "NONE"
)

// DefaultAPIURL is Epic's production web API host.
const DefaultAPIURL = "https://api.epicgames.dev"

type Config struct {
	Method     Method
	APIURL     string
	HTTPClient *http.Client
}

// Validator reports the entitlements an Epic login proves. It is safe for
// concurrent use.
type Validator struct {
	method Method
	apiURL string
	client *http.Client
}

func NewValidator(cfg Config) (*Validator, error) {
	v := &Validator{
		method: cfg.Method,
		apiURL: strings.TrimRight(cfg.APIURL, "/"),
		client: cfg.HTTPClient,
	}
	if v.method == "" {
		v.method = MethodEpic
	}
	if v.apiURL == "" {
		v.apiURL = DefaultAPIURL
	}
	if v.client == nil {
		v.client = &http.Client{Timeout: 10 * time.Second}
	}

	switch v.method {
	case MethodEpic:
		u, err := url.Parse(v.apiURL)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return nil, fmt.Errorf("epic: invalid API URL %q", cfg.APIURL)
		}
	case MethodNone:
	default:
		return nil, fmt.Errorf("epic: unknown auth method %q (want EPIC)", cfg.Method)
	}

	return v, nil
}

func (v *Validator) Method() Method { return v.method }

// Fallback returns the entitlements for a player with none verified.
func (v *Validator) Fallback() []string {
	if v.method == MethodNone {
		return append([]string(nil), Catalog...)
	}
	return []string{}
}

var ErrDisabled = errors.New("epic ownership verification disabled")

var userIdPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ValidUserId reports whether id is shaped like an Epic account id.
func ValidUserId(id string) bool { return userIdPattern.MatchString(id) }

// Token is the subset of an Epic token's claims the server reads.
type Token struct {
	// Subject is the Epic account id the token was issued to.
	Subject string `json:"sub"`
	// SandboxId is the store namespace the game was launched from.
	SandboxId string `json:"pfsid"`
	Expiry    int64  `json:"exp"`
}

// ParseToken decodes an Epic token's claims WITHOUT verifying its signature.
// The result is only good for rejecting a bad login early. Epic is what
// actually authenticates the token when we present it.
func ParseToken(accessToken string) (*Token, error) {
	parts := strings.Split(strings.TrimPrefix(accessToken, "eg1~"), ".")
	if len(parts) != 3 {
		return nil, errors.New("not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, fmt.Errorf("decode claims: %w", err)
	}
	var tok Token
	if err := json.Unmarshal(payload, &tok); err != nil {
		return nil, fmt.Errorf("decode claims: %w", err)
	}
	return &tok, nil
}

// Entitlements returns the Catalog items Epic says the player owns. epicId is
// the claimed epic_userid and accessToken the Epic token from the same login.
//
// Epic authenticates the token and only lets it query its own account, so a
// successful answer also proves the login really is epicId.
func (v *Validator) Entitlements(ctx context.Context, accessToken, epicId string) ([]string, error) {
	if v.method == MethodNone {
		return nil, ErrDisabled
	}
	if accessToken == "" {
		return nil, errors.New("no access_token supplied")
	}
	if !ValidUserId(epicId) {
		return nil, errors.New("invalid epic_userid")
	}

	tok, err := ParseToken(accessToken)
	if err != nil {
		return nil, fmt.Errorf("parse token: %w", err)
	}
	if tok.Subject != epicId {
		return nil, errors.New("token account does not match epic_userid")
	}
	if tok.SandboxId != Namespace {
		return nil, fmt.Errorf("token is for sandbox %q, want %s", tok.SandboxId, Namespace)
	}
	if tok.Expiry != 0 && !time.Now().Before(time.Unix(tok.Expiry, 0)) {
		return nil, errors.New("token expired")
	}

	return v.ownership(ctx, accessToken, epicId)
}

type ownershipItem struct {
	Namespace string `json:"namespace"`
	ItemId    string `json:"itemId"`
	Owned     bool   `json:"owned"`
}

type epicError struct {
	ErrorCode    string `json:"errorCode"`
	ErrorMessage string `json:"errorMessage"`
}

// ownership calls Epic's ecom ownership endpoint for every Catalog item.
func (v *Validator) ownership(ctx context.Context, accessToken, epicId string) ([]string, error) {
	q := url.Values{}
	for _, item := range Catalog {
		q.Add("nsCatalogItemId", Namespace+":"+item)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		v.apiURL+"/epic/ecom/v1/platforms/EPIC/identities/"+epicId+"/ownership?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimPrefix(accessToken, "eg1~"))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Octopussy")

	resp, err := v.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("epic request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read epic response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		var e epicError
		if json.Unmarshal(body, &e) == nil && e.ErrorCode != "" {
			return nil, fmt.Errorf("epic returned %s: %s", resp.Status, e.ErrorCode)
		}
		return nil, fmt.Errorf("epic returned %s", resp.Status)
	}

	var items []ownershipItem
	if err := json.Unmarshal(body, &items); err != nil {
		return nil, fmt.Errorf("decode epic response: %w", err)
	}

	known := make(map[string]bool, len(Catalog))
	for _, item := range Catalog {
		known[item] = true
	}

	owned := []string{}
	seen := map[string]bool{}
	for _, item := range items {
		if !item.Owned || item.Namespace != Namespace || !known[item.ItemId] || seen[item.ItemId] {
			continue
		}
		seen[item.ItemId] = true
		owned = append(owned, item.ItemId)
	}
	return owned, nil
}
