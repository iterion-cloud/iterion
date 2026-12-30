package main

import (
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

// config is what the environment says. The gateway shares no variable with the
// iterion server: its database, its database user and its sealing keys are its
// own (ADR-196, decision 9).
type config struct {
	listen, internal string
	mongoURI, db     string
	sealer           seal.Sealer
	// location is where a budget's day starts.
	location *time.Location
	// strict refuses every call while no majority of the database answers.
	strict bool
	// allowPrivate lets a provider be at a private address: a model served in
	// the same network, or a test.
	allowPrivate bool
	maxCalls     int
	callFor      time.Duration
}

func readConfig(getenv func(string) string) (config, error) {
	c := config{
		listen:   or(getenv("ITERION_LLM_GATEWAY_LISTEN"), ":8080"),
		internal: or(getenv("ITERION_LLM_GATEWAY_INTERNAL_LISTEN"), ":9090"),
		mongoURI: getenv("ITERION_LLM_GATEWAY_MONGO_URI"),
		db:       or(getenv("ITERION_LLM_GATEWAY_MONGO_DB"), "iterion_llm_gateway"),
	}
	var errs []error
	if c.mongoURI == "" {
		errs = append(errs, errors.New("ITERION_LLM_GATEWAY_MONGO_URI is required"))
	}
	var err error
	if c.sealer, err = seal.NewKeyRingFromConfig(getenv("ITERION_LLM_GATEWAY_SECRETS_KEY"),
		getenv("ITERION_LLM_GATEWAY_SECRETS_KEYS"), getenv("ITERION_LLM_GATEWAY_SECRETS_KEY_ID")); err != nil {
		errs = append(errs, fmt.Errorf("the sealing key (ITERION_LLM_GATEWAY_SECRETS_KEY or _KEYS and _KEY_ID): %w", err))
	}
	// Without a zone, a budget's day would start at an hour nobody chose.
	if zone := getenv("ITERION_LLM_GATEWAY_TIMEZONE"); zone == "" {
		errs = append(errs, errors.New("ITERION_LLM_GATEWAY_TIMEZONE is required, for example Europe/Paris"))
	} else if c.location, err = time.LoadLocation(zone); err != nil {
		errs = append(errs, fmt.Errorf("ITERION_LLM_GATEWAY_TIMEZONE: %w", err))
	}
	parse(getenv, &errs, "ITERION_LLM_GATEWAY_STRICT", &c.strict, strconv.ParseBool)
	parse(getenv, &errs, "ITERION_LLM_GATEWAY_ALLOW_PRIVATE_PROVIDERS", &c.allowPrivate, strconv.ParseBool)
	parse(getenv, &errs, "ITERION_LLM_GATEWAY_MAX_CALLS", &c.maxCalls, strconv.Atoi)
	parse(getenv, &errs, "ITERION_LLM_GATEWAY_CALL_TIMEOUT", &c.callFor, time.ParseDuration)
	if c.callFor == 0 {
		c.callFor = 30 * time.Minute
	}
	return c, errors.Join(errs...)
}

// parse reads an optional variable. A value it cannot read is an error, never
// the default.
func parse[T any](getenv func(string) string, errs *[]error, name string, into *T, read func(string) (T, error)) {
	s := getenv(name)
	if s == "" {
		return
	}
	v, err := read(s)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s: %w", name, err))
		return
	}
	*into = v
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
