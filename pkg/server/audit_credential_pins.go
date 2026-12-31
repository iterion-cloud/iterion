package server

import (
	"errors"
	"maps"
	"net/url"
	"reflect"
	"regexp"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/pluginsource"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/trigger"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// credentialPinAudit is what a row's audit line records about where the row
// sends credentials: the stored records it spends (an api key id per
// provider, a secret id per workflow name, a binding's secret id) and the
// destinations those credentials travel to (a forge base URL, a binding's
// allowed hosts). An exfiltration by repointing a pin is an edit of exactly
// these fields, so every row that holds one records them on create and edit,
// and on delete where the route holds the row it deletes (webhook, binding,
// schedule, trigger subscription); a plugin source and a forge connection are
// deleted by id without reading the row, so their delete line names the id
// only. Ids, URLs and host names only: a value, a fingerprint or a last4
// never enters it, and every URL passes through auditURL.
//
// Each value is a private copy — the audit insert is detached, and a route
// strips swept pins from its own row in place after it queues the line — and
// never nil: an empty map or list is the recorded "no pin".
type credentialPinAudit map[string]any

// put records the pins into meta. With before (an edit; nil on a create or a
// delete), each field whose value the edit changed also carries the prior
// value under "<field>_before": a repoint and the restore that follows are
// two lines that each show the swap.
func (after credentialPinAudit) put(meta map[string]any, before credentialPinAudit) {
	for k, v := range after {
		meta[k] = v
		if before == nil {
			continue
		}
		if prev, ok := before[k]; ok && !reflect.DeepEqual(prev, v) {
			meta[k+"_before"] = prev
		}
	}
}

// auditPinMap copies a pin map for an audit line.
func auditPinMap(pins map[string]string) map[string]string {
	out := make(map[string]string, len(pins))
	maps.Copy(out, pins)
	return out
}

// auditPinList copies a list (allowed hosts) for an audit line.
func auditPinList(items []string) []string {
	out := make([]string, len(items))
	copy(out, items)
	return out
}

// webhookPinAudit is a webhook config's credential pins.
func webhookPinAudit(cfg webhooks.Config) credentialPinAudit {
	return credentialPinAudit{
		"forge_base_url":   auditURL(cfg.ForgeBaseURL),
		"key_overrides":    auditPinMap(cfg.KeyOverrides),
		"secret_overrides": auditPinMap(cfg.SecretOverrides),
	}
}

// triggerPinAudit is a trigger subscription's credential pins.
func triggerPinAudit(sub trigger.Subscription) credentialPinAudit {
	return credentialPinAudit{
		"key_overrides":    auditPinMap(sub.KeyOverrides),
		"secret_overrides": auditPinMap(sub.SecretOverrides),
	}
}

// schedulePinAudit is a schedule's credential pins: its key pins (a
// schedule carries no secret override), the repository its clone credential
// is sent to, and the repo integration that credential comes from.
func schedulePinAudit(sb cloudsched.ScheduledBot) credentialPinAudit {
	return credentialPinAudit{
		"key_overrides":       auditPinMap(sb.KeyOverrides),
		"repo_url":            auditURL(sb.RepoURL),
		"repo_integration_id": sb.RepoIntegrationID,
	}
}

// bindingPinAudit is a bot secret binding's credential pins: the secret it
// materialises, the hosts that secret may be sent to, and the secret a
// context binding fetches its source with and the repository it sends it to.
func bindingPinAudit(b secrets.BotSecretBinding) credentialPinAudit {
	contextSecretID, contextGitURL := "", ""
	if b.Context != nil {
		contextSecretID = b.Context.SecretID
		contextGitURL = auditURL(b.Context.GitURL)
	}
	return credentialPinAudit{
		"secret_id":         b.SecretID,
		"allowed_hosts":     auditPinList(b.AllowedHosts),
		"context_secret_id": contextSecretID,
		"context_git_url":   contextGitURL,
	}
}

// forgeConnectionPinAudit is a forge connection's destinations: the forge
// its token is sent to, and the base the hooks it installs deliver to.
func forgeConnectionPinAudit(conn forge.Connection) credentialPinAudit {
	return credentialPinAudit{
		"forge_base_url":   auditURL(conn.ForgeBaseURL),
		"webhook_base_url": auditURL(conn.WebhookBaseURL),
	}
}

// pluginSourcePinAudit is a plugin source's credential pin: the secret it
// clones with and the repository that secret is sent to.
func pluginSourcePinAudit(ps pluginsource.PluginSource) credentialPinAudit {
	return credentialPinAudit{
		"git_url":   auditURL(ps.GitURL),
		"secret_id": ps.SecretID,
	}
}

// auditURLUnparseable is what an audit line records for a URL-valued pin
// auditURL cannot take apart: a credential may sit anywhere in it.
const auditURLUnparseable = "unparseable"

// scpLikeGitURL is an scp-like clone address, "user@host:path": the user is
// a login name, never a secret, but it is dropped like any userinfo.
var scpLikeGitURL = regexp.MustCompile(`^[A-Za-z0-9._~-]+@([A-Za-z0-9.-]+:[^@?#\s]*)$`)

// auditURL is the one form every URL-valued pin takes in audit meta: the
// destination — scheme, host, port and path — and nothing that can carry a
// credential. The userinfo (a token rides as user or password), the query
// (?private_token=, ?access_token=) and the fragment are dropped. An
// scp-like "user@host:path" keeps "host:path"; a scheme-less value with no
// '@', '?' or '#' has nowhere to hold a credential and is kept as is; any
// other value is recorded as auditURLUnparseable, never cut at a guessed
// boundary that could leave part of a password behind.
func auditURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" && u.Host != "" && u.Opaque == "" {
		return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}).String()
	}
	if m := scpLikeGitURL.FindStringSubmatch(raw); m != nil {
		return m[1]
	}
	if !strings.Contains(raw, "://") && !strings.ContainsAny(raw, "@?# \t\n") {
		return raw
	}
	return auditURLUnparseable
}

// triggerSubscriptionAuditMeta is the meta of a trigger.subscription.* line:
// what the subscription launches, under which credentials. before is the
// stored row an edit replaced, nil otherwise.
func triggerSubscriptionAuditMeta(sub trigger.Subscription, before *trigger.Subscription) map[string]any {
	meta := map[string]any{
		"bot_id":        sub.BotID,
		"repo":          sub.Repo,
		"connection_id": sub.ConnectionID,
		"invocation":    string(sub.Invocation),
		"enabled":       sub.Enabled,
		"origin":        sub.Origin,
	}
	var prev credentialPinAudit
	if before != nil {
		prev = triggerPinAudit(*before)
		for k, v := range map[string]string{"bot_id": before.BotID, "repo": before.Repo, "connection_id": before.ConnectionID} {
			if meta[k] != v {
				meta[k+"_before"] = v
			}
		}
	}
	triggerPinAudit(sub).put(meta, prev)
	return meta
}

// auditRepo is a repo URL as an audit line records it: the URL as auditURL
// records it (no userinfo, query or fragment), and the
// origin the repo's forge calls go to — scheme://host[:port], lower-cased,
// the scheme's default port dropped — so the line names the destination of
// the credential the repo is read with, whatever spelling the URL used. The
// error never quotes the URL: it may hold the userinfo this drops.
func auditRepo(raw string) (repo, origin string, err error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", errors.New("repo url does not parse")
	}
	if u.Scheme == "" || u.Host == "" {
		return "", "", errors.New("repo url names no scheme or host")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return auditURL(raw), scheme + "://" + host, nil
}
