package other

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"

	"github.com/google/uuid"
	"github.com/thepeacockproject/Octopussy/internal/api/shared"
	"github.com/thepeacockproject/Octopussy/internal/epic"
	"github.com/thepeacockproject/Octopussy/internal/jwt"
	"github.com/thepeacockproject/Octopussy/internal/steam"
)

// maxFormBody caps how much of an oauth request body we read, guarding against
// an oversized body while staying well above any real login payload.
const maxFormBody = 1 << 20 // 1 MiB

var steamUserIdPattern = regexp.MustCompile(`^\d{1,20}$`)

// oAuthTokenResponse is the body returned by POST /oauth/token.
type oAuthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	ExpiresIn    int    `json:"expires_in"`
	TokenType    string `json:"token_type"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

// handleOAuthToken issues a signed access token for an external login. It is the
// Go counterpart to Peacock's handleOAuthToken / the IOI kauth oauth/token
// endpoint. The request is form-encoded; the response carries an RS256 JWT
// shaped like the game's real tokens.
//
// TODO: support the refresh_token grant.
func (c *Handler) handleOAuthToken(w http.ResponseWriter, r *http.Request) {
	form, err := parseAuthForm(r)
	if err != nil {
		c.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid form body"})
		return
	}

	switch form.Get("grant_type") {
	case "external_steam":
		c.handleOAuthTokenForSteam(w, r, form)
	case "external_epic":
		c.handleOAuthTokenForEpic(w, r, form)
	default:
		c.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported grant_type"})
	}
}

// handleOAuthTokenForSteam handles the external_steam grant. The login carries
// a Steam ticket, which also proves the player's entitlements.
func (c *Handler) handleOAuthTokenForSteam(w http.ResponseWriter, r *http.Request, form url.Values) {
	steamId := form.Get("steam_userid")
	if !steamUserIdPattern.MatchString(steamId) {
		c.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid steam_userid"})
		return
	}

	userId, ok := c.ensureUser(w, r, form, "steam", steamId)
	if !ok {
		return
	}

	ents, err := c.Steam.Entitlements(r.Context(),
		form.Get("steam_clienttoken"), form.Get("steam_identity"), steamId)
	if !errors.Is(err, steam.ErrDisabled) {
		c.storeEntitlements(r.Context(), "steam", userId, steamId, ents, err)
	}

	c.issueToken(w, r, form, jwt.Claims{
		Platform: "steam",
		UserId:   steamId,
		PIS:      form.Get("steam_appid"),
		RegisteredClaims: jwt.RegisteredClaims{
			Subject: userId,
		},
	})
}

// handleOAuthTokenForEpic handles the external_epic grant. The login carries
// the player's Epic token, which Epic accepts as proof of what they own.
func (c *Handler) handleOAuthTokenForEpic(w http.ResponseWriter, r *http.Request, form url.Values) {
	epicId := form.Get("epic_userid")
	if !epic.ValidUserId(epicId) {
		c.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid epic_userid"})
		return
	}

	userId, ok := c.ensureUser(w, r, form, "epic", epicId)
	if !ok {
		return
	}

	accessToken := form.Get("access_token")
	ents, err := c.Epic.Entitlements(r.Context(), accessToken, epicId)
	if !errors.Is(err, epic.ErrDisabled) {
		c.storeEntitlements(r.Context(), "epic", userId, epicId, ents, err)
	}

	// Epic has no app id in the form: the store the game was bought from is
	// the sandbox its token was issued for.
	sandboxId := ""
	if tok, err := epic.ParseToken(accessToken); err == nil {
		sandboxId = tok.SandboxId
	}

	c.issueToken(w, r, form, jwt.Claims{
		Platform:   "epic",
		UserId:     epicId,
		PIS:        sandboxId,
		EpicDevice: form.Get("device_id"),
		RegisteredClaims: jwt.RegisteredClaims{
			Subject: userId,
		},
	})
}

// ensureUser resolves the profile a platform login belongs to and persists it
// on first login. When it reports false the error response is already written.
func (c *Handler) ensureUser(w http.ResponseWriter, r *http.Request, form url.Values, platform, platformId string) (userId string, ok bool) {
	// Reuse a supplied profile id, else derive a stable one from the external
	// identity so the same account always maps to the same profile.
	userId = form.Get("pId")
	if userId == "" {
		userId = uuid.NewSHA1(uuid.NameSpaceOID, []byte(platform+":"+platformId)).String()
	}

	// Existing rows are left untouched. The external user id seeds the initial
	// gamertag.
	if err := c.Persistence.EnsureUser(r.Context(), userId, platformId, platform, platformId); err != nil {
		c.Log.Error("failed to persist user", slog.String("error", err.Error()))
		c.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not issue token"})
		return "", false
	}
	return userId, true
}

// storeEntitlements records what a platform's validator answered for a login:
// the entitlements it proved, or the error that stopped it. On failure the
// previously stored set is kept, and login proceeds.
func (c *Handler) storeEntitlements(ctx context.Context, platform, userId, platformId string, ents []string, err error) {
	if err == nil && len(ents) > 0 {
		if err := c.Persistence.SetEntitlements(ctx, platform, platformId, ents); err != nil {
			c.Log.Error("failed to store entitlements",
				slog.String("profile", userId), slog.String("error", err.Error()))
		}
		return
	}

	reason := "no entitlements returned"
	if err != nil {
		reason = err.Error()
	}

	stored, getErr := c.Persistence.GetEntitlements(ctx, platform, platformId)
	if getErr == nil && len(stored) > 0 {
		c.Log.Warn("could not refresh entitlements; recently acquired DLC may not show",
			slog.String("profile", userId), slog.String("platform", platform), slog.String("reason", reason))
		return
	}
	c.Log.Error("could not get entitlements for user",
		slog.String("profile", userId), slog.String("platform", platform), slog.String("reason", reason))
}

// issueToken signs the access token for an accepted login and writes the
// response. The caller's claims identify the login (platform, external user
// id, profile, and anything specific to its store); the claims every grant
// shares are filled in here.
func (c *Handler) issueToken(w http.ResponseWriter, r *http.Request, form url.Values, claims jwt.Claims) {
	userId := claims.Subject
	grantType := form.Get("grant_type")
	gs := form.Get("gs")

	claims.ClientId = userId
	claims.Roles = "user"
	claims.UniqueName = userId
	claims.AuthMethod = grantType
	claims.Country = "??"
	claims.Locale = form.Get("locale")
	claims.Region = form.Get("rgn")
	claims.GameServer = gs
	claims.BuildId = form.Get("buildid")
	claims.Scope = []string{"ioi:games"}
	claims.Issuer = shared.RequestBaseURL(r)
	claims.Audience = jwt.Audience(gs)

	access, err := c.JWT.Sign(claims)
	if err != nil {
		c.Log.Error("failed to sign token", slog.String("error", err.Error()))
		c.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not issue token"})
		return
	}

	c.Log.Info("issued access token",
		slog.String("profile", userId),
		slog.String("platform", claims.Platform),
		slog.String("grant", grantType),
	)

	c.WriteJSON(w, http.StatusOK, oAuthTokenResponse{
		AccessToken:  access,
		ExpiresIn:    int(c.JWT.TTL().Seconds()),
		TokenType:    "bearer",
		RefreshToken: userId,
		Scope:        "ioi:games offline_access",
	})
}

// parseAuthForm parses an x-www-form-urlencoded login body WITHOUT trusting the
// Content-Type header. The game lies to us about it's Content-Type, so we
// can't use net/http.
func parseAuthForm(r *http.Request) (url.Values, error) {
	values := url.Values{}
	for k, v := range r.URL.Query() {
		values[k] = append(values[k], v...)
	}
	if r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxFormBody))
		if err != nil {
			return nil, err
		}
		parsed, err := url.ParseQuery(string(body))
		if err != nil {
			return nil, err
		}
		for k, v := range parsed {
			values[k] = append(values[k], v...)
		}
	}
	return values, nil
}
