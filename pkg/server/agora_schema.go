package server

import (
	"maps"
	"net/http"

	"github.com/iterion-cloud/iterion/pkg/agora"
)

// agoraSchemas describes the relay's routes. The contract is agora.relay/0,
// in iterion-cloud/agora: this names its types and its refusals here.
func agoraSchemas() map[string]routeOp {
	const door = "It takes an Agora device token and refuses every other credential."
	refusals := func(more map[int]string) map[int]string {
		out := map[int]string{
			http.StatusBadRequest:      "The request does not follow the contract (malformed)",
			http.StatusUnauthorized:    "The device token is missing, expired, revoked or of another kind (token_refused)",
			http.StatusForbidden:       "Agora is not enabled for the device's organisation (not_enabled)",
			http.StatusTooManyRequests: "A rate is exceeded: setting names it, and Retry-After says when to ask again (rate_exceeded)",
		}
		maps.Copy(out, more)
		return out
	}
	const (
		unknownLog = "There is no such log, or the account may not read it: the answer is the same (unknown_log)"
		notAllowed = "Agora is not enabled for the device's organisation (not_enabled), or the account may not do this (not_allowed)"
		tooLarge   = "The body is larger than an entry may be: setting names the ceiling (entry_too_large)"
		volume     = "The organisation, or the account in the directory, keeps as much as it may: setting names the ceiling (volume_exceeded)"
		reused     = "The same request came before with another content (request_reused)"
	)
	const logs, log, packages = agoraPrefix + "v0/logs", agoraPrefix + "v0/logs/{log}", agoraPrefix + "v0/key-packages"
	return map[string]routeOp{
		"GET " + agoraPrefix + "versions": {
			response: agora.Versions{}, errors: refusals(nil),
			description: "The versions of the relay contract this server speaks (ADR-194). " + door,
		},
		"GET " + agoraPrefix + "v0/relay": {
			response: agora.Hello{}, errors: refusals(nil),
			description: "The account and the device of the token, the log that is the organisation's directory, and the limits of this relay. " + door,
		},
		"GET " + logs: {
			response: agora.Logs{}, errors: refusals(map[int]string{http.StatusForbidden: notAllowed}),
			query:       []queryParam{{name: "all", description: "true lists every log of the organisation, for its administrators alone.", schemaType: "boolean"}},
			description: "The logs the account can read. " + door,
		},
		"POST " + logs: {
			request: agora.CreateLog{}, response: agora.LogView{},
			errors:      refusals(map[int]string{http.StatusConflict: reused, http.StatusInsufficientStorage: volume}),
			description: "Create a log, whose first administrator is the account. The same request answers the same log. " + door,
		},
		"DELETE " + log: {
			responseStatus: http.StatusNoContent,
			errors:         refusals(map[int]string{http.StatusForbidden: notAllowed, http.StatusNotFound: unknownLog}),
			description:    "Close a log for good, as an administrator of it or of the organisation. What it holds stays readable until it is emptied. " + door,
		},
		"GET " + log + "/entries": {
			response: agora.Page{}, errors: refusals(map[int]string{http.StatusNotFound: unknownLog}),
			query:       []queryParam{{name: "after", description: "The number the page starts after, 0 by default.", schemaType: "integer"}},
			description: "The entries after a number, in order and without a gap: at most 256 of them and 8 MiB. last is where the log ends. " + door,
		},
		"POST " + log + "/entries": {
			request: agora.Append{}, response: agora.Appended{},
			errors: refusals(map[int]string{
				http.StatusNotFound: unknownLog, http.StatusRequestEntityTooLarge: tooLarge, http.StatusInsufficientStorage: volume,
				http.StatusConflict: "The same request came before with another content (request_reused), a group change came after the position a note cites (stale_note, with last_change), or the log is closed (log_closed)",
			}),
			description: "Append an entry and answer its number. The same request answers the number it got first. " + door,
		},
		"POST " + agoraPrefix + "v0/wait": {
			request: agora.Wait{}, response: agora.Ready{},
			errors:      refusals(map[int]string{http.StatusServiceUnavailable: "The server is about to stop: ask again (draining)"}),
			description: "Wait until one of up to 256 logs has another last number than the one given, or cannot be read, and answer every log in that case. Both fields are empty when nothing happened in time, or when the server is about to stop. " + door,
		},
		"GET " + log + "/access": {
			response: agora.Access{}, errors: refusals(map[int]string{http.StatusForbidden: notAllowed, http.StatusNotFound: unknownLog}),
			description: "The access list of a log. " + door,
		},
		"PUT " + log + "/access/{account}": {
			request: agora.Grant{}, responseStatus: http.StatusNoContent,
			errors:      refusals(map[int]string{http.StatusForbidden: notAllowed, http.StatusNotFound: unknownLog}),
			description: "Put an account of the organisation on the access list of a log. " + door,
		},
		"DELETE " + log + "/access/{account}": {
			responseStatus: http.StatusNoContent,
			errors:         refusals(map[int]string{http.StatusForbidden: notAllowed, http.StatusNotFound: unknownLog}),
			description:    "Take an account off the access list of a log. " + door,
		},
		"GET " + packages: {
			response: agora.Stock{}, errors: refusals(nil),
			description: "What is left of the key packages this device published. " + door,
		},
		"POST " + packages: {
			request: agora.Publish{}, response: agora.Stock{},
			errors:      refusals(map[int]string{http.StatusRequestEntityTooLarge: tooLarge, http.StatusInsufficientStorage: volume}),
			description: "Publish up to 64 key packages of this device. One published twice counts once, by its bytes. " + door,
		},
		"POST " + packages + "/take": {
			request: agora.Take{}, response: agora.Taken{},
			errors: refusals(map[int]string{
				http.StatusNotFound: "There is no such device in the organisation (unknown_device), or it has no package left (no_key_package)",
				http.StatusConflict: reused, http.StatusInsufficientStorage: volume,
			}),
			description: "Take a key package of a device: an ordinary one is handed out once, then the last-resort one each time. " + door,
		},
	}
}
