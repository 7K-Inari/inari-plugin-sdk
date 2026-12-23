package pluginsdk

import extensionv1 "github.com/7K-Inari/inari-api/contract/extension/v1"

// SupportedBackendContracts returns the contract IDs implemented by this SDK.
// A new slice is returned on every call so callers cannot mutate SDK policy.
func SupportedBackendContracts() []string {
	return []string{extensionv1.BackendContractV1}
}

// ParseBackendDeclaration parses and validates a backend declaration from a
// full extension document or spec object. Missing backend metadata fails with
// contract_required; malformed declarations remain distinct.
func ParseBackendDeclaration(data []byte) ([]string, error) {
	contracts, err := extensionv1.DecodeSpec(data)
	if err != nil {
		return nil, err
	}
	if err := extensionv1.ValidateDeclaration(contracts, true, false); err != nil {
		return nil, err
	}
	return append([]string(nil), contracts.Backend...), nil
}
