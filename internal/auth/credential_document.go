package auth

import "encoding/json"

// credentialObject keeps unknown values as raw JSON, including integers that
// cannot be represented exactly by float64. Only fields owned by Auth are
// replaced during a credential save.
func credentialObject(raw json.RawMessage) (map[string]any, error) {
	var fields map[string]json.RawMessage
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
	}
	doc := make(map[string]any, len(fields))
	for key, value := range fields {
		doc[key] = value
	}
	return doc, nil
}

func mergeCredentialDocument(raw []byte, c Credentials) (map[string]any, error) {
	doc, err := credentialObject(raw)
	if err != nil {
		return nil, err
	}
	token, account := doc, doc
	if authRaw, nested := doc["auth"]; len(raw) == 0 || nested {
		// A flat document may have unrelated "account" metadata. Only nested
		// credentials use that key as their authoritative account object.
		tokenRaw, _ := authRaw.(json.RawMessage)
		accountRaw, _ := doc["account"].(json.RawMessage)
		token, err = credentialObject(tokenRaw)
		if err != nil {
			return nil, err
		}
		account, err = credentialObject(accountRaw)
		if err != nil {
			return nil, err
		}
		doc["auth"], doc["account"] = token, account
	}
	token["accessToken"] = c.AccessToken
	token["refreshToken"] = c.RefreshToken
	token["expiresAt"] = c.ExpiresAt
	token["domain"] = c.Domain
	account["uid"] = c.UID
	account["enterpriseId"] = c.EnterpriseID
	account["nickname"] = c.Nickname
	mergeOptionalCredentialString(token, "tokenType", c.TokenType)
	for key, value := range map[string]string{
		"type": c.AccountType, "oneidAccountId": c.OneIDAccountID,
		"idp": c.IDP, "departmentFullName": c.DepartmentFullName,
	} {
		mergeOptionalCredentialString(account, key, value)
	}
	doc["_import_disabled"] = c.ImportDisabled
	if c.DeviceID != "" {
		doc["_device_identity"] = c.DeviceID
	}
	if c.DeviceProfile.Version != 0 {
		profileRaw, _ := doc["_device_profile"].(json.RawMessage)
		profile, err := credentialObject(profileRaw)
		if err != nil {
			return nil, err
		}
		knownRaw, err := json.Marshal(c.DeviceProfile)
		if err != nil {
			return nil, err
		}
		known, err := credentialObject(knownRaw)
		if err != nil {
			return nil, err
		}
		for key, value := range known {
			profile[key] = value
		}
		doc["_device_profile"] = profile
	}
	return doc, nil
}

func mergeOptionalCredentialString(fields map[string]any, key, value string) {
	if value != "" {
		fields[key] = value
		return
	}
	// Legacy optional fields can contain unrelated objects, numbers or null.
	// Preserve those extensions, while allowing a recognized string to clear.
	if raw, ok := fields[key].(json.RawMessage); ok {
		var previous *string
		if json.Unmarshal(raw, &previous) == nil && previous != nil {
			fields[key] = value
		}
	}
}
