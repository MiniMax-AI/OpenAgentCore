package feishu

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Scan-to-create is Feishu's device flow for registering an app: begin returns a URL to show
// as a QR code and a device code to poll with; after the person scans and confirms, the poll
// returns the new app's ID and secret. The SDK's helper for this polls in memory and cannot
// continue after a restart, so the flow is implemented here with its state in the bot's row.
// Device codes and app secrets never leave the plugin.

// botScopes are the app-identity scopes the new app asks for on top of Feishu's default
// template: what this version uses, all of them granted without review. Without
// im:message.group_msg the bot never receives topic replies that do not mention it.
var botScopes = []string{
	"im:message", "im:message:readonly", "im:message:send_as_bot", "im:message:update",
	"im:message.p2p_msg:readonly", "im:message.group_at_msg:readonly", "im:message.group_msg",
	"im:chat:readonly", "application:bot.basic_info:read",
	"cardkit:card:read", "cardkit:card:write",
}

// addons pre-fills those scopes on the confirmation page, in the encoding of the official
// SDKs: gzip, then unpadded URL-safe base64.
var addons = func() string {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	body, _ := json.Marshal(map[string]any{"scopes": map[string]any{"tenant": botScopes}})
	_, _ = zw.Write(body)
	_ = zw.Close()
	return base64.RawURLEncoding.EncodeToString(buf.Bytes())
}()

var (
	appIDPattern = regexp.MustCompile(`^cli_[0-9a-fA-F]{16}$`)
	// A verification URL is shown to a person as a QR code, so only Feishu's own pages pass.
	verificationHosts = map[string]bool{"open.feishu.cn": true, "accounts.feishu.cn": true, "open.larksuite.com": true, "accounts.larksuite.com": true}
	// Poll answers that are part of the flow although they come with an HTTP error status.
	flowErrors = map[string]bool{"authorization_pending": true, "slow_down": true, "access_denied": true, "expired_token": true, "invalid_grant": true}
)

// registrar talks to Feishu's app registration endpoint.
type registrar struct {
	feishu, lark string // the accounts hosts of the two brands
}

type registration struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURL string `json:"verification_uri_complete"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
	Error           string `json:"error"`
	ClientID        string `json:"client_id"`
	ClientSecret    string `json:"client_secret"`
	UserInfo        struct {
		TenantBrand string `json:"tenant_brand"`
	} `json:"user_info"`
}

var registrationHTTP = &http.Client{
	Timeout: 15 * time.Second,
	// A redirect is never part of the flow.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (r registrar) call(ctx context.Context, brand string, form url.Values) (registration, error) {
	var out registration
	host := r.feishu
	if brand == "lark" {
		host = r.lark
	}
	unavailable := errors.New("Feishu's app registration service is not answering. Try again in a moment.")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"/oauth/v1/app/registration", strings.NewReader(form.Encode()))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := registrationHTTP.Do(req)
	if err != nil {
		return out, unavailable
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 65536))
	if err != nil || json.Unmarshal(raw, &out) != nil || (resp.StatusCode != http.StatusOK && !flowErrors[out.Error]) {
		return out, unavailable
	}
	return out, nil
}

// beginRegistration starts the flow for b and fills in what the caller shows: the URL to
// scan and how long it is good for.
func (s *Service) beginRegistration(ctx context.Context, b *bot) error {
	if _, err := s.reg.call(ctx, "feishu", url.Values{"action": {"init"}}); err != nil {
		return err
	}
	v, err := s.reg.call(ctx, "feishu", url.Values{
		"action":            {"begin"},
		"archetype":         {"PersonalAgent"},
		"auth_method":       {"client_secret"},
		"request_user_info": {"open_id tenant_brand"},
	})
	if err != nil {
		return err
	}
	if v.DeviceCode == "" || v.UserCode == "" || v.Error != "" {
		return errors.New("Feishu did not return a registration session. Try again in a moment.")
	}
	if v.VerificationURL == "" {
		v.VerificationURL = "https://open.feishu.cn/page/cli?user_code=" + url.QueryEscape(v.UserCode)
	}
	u, err := url.Parse(v.VerificationURL)
	if err != nil || u.Scheme != "https" || !verificationHosts[u.Host] || u.User != nil {
		return errors.New("Feishu returned a verification address that is not one of its own pages.")
	}
	q := u.Query()
	q.Set("addons", addons)
	u.RawQuery = q.Encode()
	if v.ExpiresIn <= 0 {
		v.ExpiresIn = 300
	}
	if v.Interval <= 0 {
		v.Interval = 5
	}
	b.VerificationURL = u.String()
	b.ExpiresAt = now() + int64(min(max(v.ExpiresIn, 30), 1800))*1000
	b.Interval = min(max(v.Interval, 1), 60)
	b.NextPollAt = now() + int64(b.Interval)*1000
	b.secret, err = s.seal(b.ID, v.DeviceCode)
	return err
}

// pollRegistrations asks Feishu about every pending registration that is due. It runs from
// one loop, so a registration is never polled twice at once, and it reads its work from the
// database, so a restart carries on where the last run stopped.
func (s *Service) pollRegistrations(ctx context.Context) {
	due, err := s.listBots(ctx, "status = ? AND next_poll_at <= ?", botPending, now())
	if err != nil {
		return
	}
	for i := range due {
		s.pollRegistration(ctx, &due[i])
	}
}

func (s *Service) pollRegistration(ctx context.Context, b *bot) {
	fail := func(code string) {
		_, _ = s.db.ExecContext(ctx, "UPDATE plugin_feishu_bots SET status = ?, error_code = ?, secret = NULL WHERE id = ? AND status = ?", botFailed, code, b.ID, botPending)
	}
	if b.ExpiresAt <= now() {
		fail("expired_token")
		return
	}
	device, err := s.open(b.ID, b.secret)
	if err != nil {
		fail("registration_failed")
		return
	}
	_, _ = s.db.ExecContext(ctx, "UPDATE plugin_feishu_bots SET next_poll_at = ? WHERE id = ?", now()+int64(b.Interval)*1000, b.ID)
	v, err := s.reg.call(ctx, b.Brand, url.Values{"action": {"poll"}, "device_code": {device}})
	if err != nil {
		return // not answering: the next interval tries again, until the code expires
	}
	// A Lark tenant is told apart only here; from then on the poll goes to Lark's host. The
	// brand is saved so that a restart keeps it.
	if v.UserInfo.TenantBrand == "lark" && b.Brand != "lark" {
		_, _ = s.db.ExecContext(ctx, "UPDATE plugin_feishu_bots SET brand = 'lark', next_poll_at = 0 WHERE id = ?", b.ID)
		return
	}
	switch {
	case v.ClientID != "" && v.ClientSecret != "":
		if !appIDPattern.MatchString(v.ClientID) || len(v.ClientSecret) > 300 {
			fail("registration_failed")
			return
		}
		b.AppID, b.Name = v.ClientID, v.ClientID
		// The bot is called what its app is called in Feishu. If Feishu cannot say yet, the
		// name is filled in when the bot connects.
		ops, _ := s.connect(b.AppID, v.ClientSecret, b.Brand)
		if name, openID, err := ops.BotInfo(ctx); err == nil {
			b.Name, b.OpenID = name, openID
		}
		if b.secret, err = s.seal(b.ID, v.ClientSecret); err != nil {
			fail("registration_failed")
			return
		}
		res, err := s.db.ExecContext(ctx, `UPDATE plugin_feishu_bots SET status = ?, app_id = ?, secret = ?, name = ?, open_id = ?, verification_url = NULL
			WHERE id = ? AND status = ?`, botActive, b.AppID, b.secret, b.Name, b.OpenID, b.ID, botPending)
		if isDuplicate(err) {
			fail("app_already_added")
		} else if err == nil {
			// The bot works from here on, with no further step. No row means the
			// registration was deleted while this poll was on its way.
			if n, _ := res.RowsAffected(); n == 1 {
				b.Status = botActive
				s.startBot(b)
				if b.CLI {
					if err := s.cliSync(ctx, b); err != nil {
						log.Printf("feishu: bot %s: the Feishu CLI for its Agent: %v", b.ID, err)
					}
				}
			}
		}
	case v.Error == "slow_down":
		b.Interval = min(b.Interval+5, 60)
		_, _ = s.db.ExecContext(ctx, "UPDATE plugin_feishu_bots SET poll_interval = ?, next_poll_at = ? WHERE id = ?", b.Interval, now()+int64(b.Interval)*1000, b.ID)
	case v.Error == "" || v.Error == "authorization_pending":
	case v.Error == "access_denied" || v.Error == "expired_token" || v.Error == "invalid_grant":
		fail(v.Error)
	default:
		fail("registration_failed")
	}
}

func isDuplicate(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1062
}
