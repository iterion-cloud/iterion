package runview

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestCredentialUserIDIsServerOnly(t *testing.T) {
	for _, field := range []string{"credential_user_id", "CredentialUserID", "credentialUserID"} {
		var spec LaunchSpec
		if err := json.Unmarshal([]byte(`{"`+field+`":"forged-administrator"}`), &spec); err != nil {
			t.Fatal(err)
		}
		if spec.CredentialUserID != "" {
			t.Fatalf("public JSON populated server-only field through %q", field)
		}
	}
	field, ok := reflect.TypeOf(LaunchSpec{}).FieldByName("CredentialUserID")
	if !ok || field.Tag.Get("json") != "-" {
		t.Fatal("credential authority lacks public JSON exclusion")
	}
	stamped := LaunchSpec{CredentialUserID: "binding-author"}
	if err := json.Unmarshal([]byte(`{"credential_user_id":"forged","CredentialUserID":"forged"}`), &stamped); err != nil {
		t.Fatal(err)
	}
	if stamped.CredentialUserID != "binding-author" {
		t.Fatal("JSON overwrote trusted authority")
	}
}
