package pluginsdk_test

import (
	"errors"
	"reflect"
	"testing"

	extensionv1 "github.com/7K-Inari/inari-api/contract/extension/v1"
	pluginsdk "github.com/7K-Inari/inari-plugin-sdk"
)

func TestSupportedBackendContractsIsDefensiveCopy(t *testing.T) {
	got := pluginsdk.SupportedBackendContracts()
	if !reflect.DeepEqual(got, []string{extensionv1.BackendContractV1}) {
		t.Fatalf("contracts = %v", got)
	}
	got[0] = "inari.plugin.v2"
	if next := pluginsdk.SupportedBackendContracts()[0]; next != extensionv1.BackendContractV1 {
		t.Fatalf("caller mutated SDK contract set: %q", next)
	}
}

func TestParseBackendDeclaration(t *testing.T) {
	doc := []byte(`spec:
  contracts:
    backend: [inari.plugin.v1, inari.plugin.v2]
    ui: {sdk: "^0.1.8", hostApi: inari.ui.v1}
`)
	got, err := pluginsdk.ParseBackendDeclaration(doc)
	if err != nil || !reflect.DeepEqual(got, []string{"inari.plugin.v1", "inari.plugin.v2"}) {
		t.Fatalf("declaration = %v, %v", got, err)
	}
	got[0] = "mutated"
	again, err := pluginsdk.ParseBackendDeclaration(doc)
	if err != nil || !reflect.DeepEqual(again, []string{"inari.plugin.v1", "inari.plugin.v2"}) {
		t.Fatalf("caller mutated parsed declaration: %v, %v", again, err)
	}
}

func TestParseBackendDeclarationStrictErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  string
		code extensionv1.ContractErrorCode
		path string
	}{
		{name: "missing from spec", doc: `{"auth":{"methods":[]}}`, code: extensionv1.CodeContractRequired, path: "spec.contracts.backend"},
		{name: "missing from full document", doc: "apiVersion: inari.io/v1alpha1\nspec:\n  kinds: [backend]\n", code: extensionv1.CodeContractRequired, path: "spec.contracts.backend"},
		{name: "empty document object", doc: `{}`, code: extensionv1.CodeContractRequired, path: "spec.contracts.backend"},
		{name: "empty contracts object", doc: `{"contracts":{}}`, code: extensionv1.CodeContractRequired, path: "spec.contracts.backend"},
		{name: "UI only", doc: `{"contracts":{"ui":{"sdk":"^0.1.8","hostApi":"inari.ui.v1"}}}`, code: extensionv1.CodeContractRequired, path: "spec.contracts.backend"},
		{name: "missing backend with malformed UI", doc: `{"contracts":{"ui":{"sdk":"bad","hostApi":"inari.ui.v1"}}}`, code: extensionv1.CodeContractRequired, path: "spec.contracts.backend"},
		{name: "null backend", doc: `{"contracts":{"backend":null}}`, code: extensionv1.CodeContractRequired, path: "spec.contracts.backend"},
		{name: "empty backend", doc: `{"contracts":{"backend":[]}}`, code: extensionv1.CodeContractMalformed, path: "spec.contracts.backend"},
		{name: "invalid backend", doc: `{"contracts":{"backend":["not-a-contract"]}}`, code: extensionv1.CodeContractMalformed, path: "spec.contracts.backend"},
		{name: "duplicate backend", doc: `{"contracts":{"backend":["inari.plugin.v1","inari.plugin.v1"]}}`, code: extensionv1.CodeContractMalformed, path: "spec.contracts.backend"},
		{name: "structural backend type", doc: `{"contracts":{"backend":"inari.plugin.v1"}}`, code: extensionv1.CodeContractMalformed, path: "spec.contracts"},
		{name: "malformed other UI half", doc: `{"contracts":{"backend":["inari.plugin.v1"],"ui":{"sdk":"bad","hostApi":"inari.ui.v1"}}}`, code: extensionv1.CodeContractMalformed, path: "spec.contracts.ui.sdk"},
		{name: "empty input", doc: "", code: extensionv1.CodeContractMalformed, path: "file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pluginsdk.ParseBackendDeclaration([]byte(tc.doc))
			var contractErr *extensionv1.ContractError
			if !errors.As(err, &contractErr) || contractErr.Code != tc.code || contractErr.Path != tc.path {
				t.Fatalf("error = %#v, want %s at %s", err, tc.code, tc.path)
			}
		})
	}
}
