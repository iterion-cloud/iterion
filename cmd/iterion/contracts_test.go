package main

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
)

func TestContracts(t *testing.T) {
	var out bytes.Buffer
	contractsCmd.SetOut(&out)
	t.Cleanup(func() { contractsCmd.SetOut(nil) })
	contractsCmd.Run(contractsCmd, nil)
	var got struct {
		Queue struct {
			Schema int `json:"schema_version"`
			Min    int `json:"min_schema_version"`
		} `json:"queue"`
		Store struct {
			Format int `json:"run_format_version"`
			Mongo  int `json:"mongo_schema_version"`
		} `json:"store"`
		Skew  string `json:"build_skew"`
		Epoch struct {
			Steps []struct {
				ID           string   `json:"id"`
				Capabilities []string `json:"capabilities"`
			} `json:"steps"`
			Capabilities []string `json:"capabilities"`
		} `json:"migrate_epoch"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Queue.Schema != queue.SchemaVersion || got.Queue.Min != queue.MinSchemaVersion || got.Store.Format != store.RunFormatVersion || got.Store.Mongo != mongostore.SchemaVersion || got.Skew == "" {
		t.Fatalf("contracts: %+v", got)
	}
	var sealing, records, enforcement, stepUp, idpTrust bool
	for _, st := range got.Epoch.Steps {
		stepUp = stepUp || (st.ID == "mfa-step-up-armed" && slices.Equal(st.Capabilities, []string{"mfa-step-up-v1"}))
		idpTrust = idpTrust || (st.ID == "mfa-idp-trust-armed" && slices.Equal(st.Capabilities, []string{"mfa-idp-trust-v1"}))
		enforcement = enforcement || (st.ID == "mfa-enforcement-armed" && slices.Equal(st.Capabilities, []string{"mfa-v1"}))
		records = records || (st.ID == "mfa-records-armed" && len(st.Capabilities) == 1 && st.Capabilities[0] == "mfa-records-v1")
		sealing = sealing || (st.ID == "password-hash-sealing" && len(st.Capabilities) == 1 && st.Capabilities[0] == "password-hash-sealing")
	}
	if !sealing || !records || !enforcement || !stepUp || !idpTrust || !slices.Equal(got.Epoch.Capabilities, []string{"mfa-idp-trust-v1", "mfa-records-v1", "mfa-step-up-v1", "mfa-v1", "password-hash-sealing"}) {
		t.Fatalf("contracts migrate_epoch = %+v, want password sealing, MFA records, enforcement, step-up and provider trust with their capabilities", got.Epoch)
	}
	args := os.Args
	t.Cleanup(func() { os.Args = args })
	for _, argv := range [][]string{{"iterion", "contracts"}, {"iterion", "--json", "contracts"}} {
		os.Args = argv
		if !isContractsInvocation() {
			t.Fatalf("telemetry not excluded for %v", argv)
		}
	}
	os.Args = []string{"iterion", "server"}
	if isContractsInvocation() {
		t.Fatal("unrelated command excluded from telemetry")
	}
}
