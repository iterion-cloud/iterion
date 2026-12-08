package server

import (
	"errors"
	"maps"
	"net/url"
	"reflect"
	"strings"

	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/pluginsource"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/trigger"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

// credentialPinAudit is what a row's audit line records about where the row
// sends credentials: the stored records it spends (an api key id per
// provider, a secret id per workflow name, a binding's secret id) and the
// destinations those credentials travel to (a forge base URL, a binding's
// allowed hosts). An exfiltration by repointing a pin is an edit of exactly
// these fields, so every row that holds one records them on create, edit and
// delete. Ids, URLs and host names only: a value, a fingerprint or a last4
// never enters it.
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
		"forge_base_url":   cfg.ForgeBaseURL,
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

// schedulePinAudit is a schedule's credential pins (key pins only: a
// schedule carries no secret override).
func schedulePinAudit(sb cloudsched.ScheduledBot) credentialPinAudit {
	return credentialPinAudit{"key_overrides": auditPinMap(sb.KeyOverrides)}
}

// bindingPinAudit is a bot secret binding's credential pins: the secret it
// materialises, the hosts that secret may be sent to, and the secret a
// context binding fetches its source with.
func bindingPinAudit(b secrets.BotSecretBinding) credentialPinAudit {
	contextSecretID := ""
	if b.Context != nil {
		contextSecretID = b.Context.SecretID
	}
	return credentialPinAudit{
		"secret_id":         b.SecretID,
		"allowed_hosts":     auditPinList(b.AllowedHosts),
		"context_secret_id": contextSecretID,
	}
}

// forgeConnectionPinAudit is the destination a forge connection pins for
// the hooks it installs.
func forgeConnectionPinAudit(conn forge.Connection) credentialPinAudit {
	return credentialPinAudit{"webhook_base_url": conn.WebhookBaseURL}
}

// pluginSourcePinAudit is a plugin source's credential pin: the secret it
// clones with and the repository that secret is sent to.
func pluginSourcePinAudit(ps pluginsource.PluginSource) credentialPinAudit {
	return credentialPinAudit{
		"git_url":   auditGitURL(ps.GitURL),
		"secret_id": ps.SecretID,
	}
}

// auditGitURL is a clone URL as an audit line records it: the userinfo of a
// scheme URL dropped (a token can ride as user or password), and the user of
// an scp-like "user@host:path" dropped the same way.
func auditGitURL(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" && u.Host != "" {
		u.User = nil
		return u.String()
	}
	if at := strings.Index(raw, "@"); at >= 0 {
		return raw[at+1:]
	}
	return raw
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

// auditRepo is a repo URL as an audit line records it: the URL with its
// userinfo dropped (a URL can carry a token as user or password), and the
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
	u.User = nil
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
	return u.String(), scheme + "://" + host, nil
}
