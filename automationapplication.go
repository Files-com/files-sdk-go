package files_sdk

import (
	"encoding/json"

	lib "github.com/Files-com/files-sdk-go/v3/lib"
)

// AutomationApplication is a Files.com API resource.
type AutomationApplication struct {
	// Stable application key.
	Key string `json:"key,omitempty" path:"key,omitempty" url:"key,omitempty"`
	// Application display name.
	Name string `json:"name,omitempty" path:"name,omitempty" url:"name,omitempty"`
	// Application branding key.
	Brand string `json:"brand,omitempty" path:"brand,omitempty" url:"brand,omitempty"`
	// URL of the application's square logo image.
	LogoUrl string `json:"logo_url,omitempty" path:"logo_url,omitempty" url:"logo_url,omitempty"`
}

// Identifier no path or id

// AutomationApplicationCollection is a list of AutomationApplication resources.
type AutomationApplicationCollection []AutomationApplication

// UnmarshalJSON decodes an API resource. A decoding error leaves the receiver unchanged.
func (a *AutomationApplication) UnmarshalJSON(data []byte) error {
	type automationApplication AutomationApplication
	var v automationApplication
	if err := json.Unmarshal(data, &v); err != nil {
		return lib.ErrorWithOriginalResponse{}.ProcessError(data, err, map[string]interface{}{})
	}

	*a = AutomationApplication(v)
	return nil
}

// UnmarshalJSON decodes a list of API resources. A decoding error leaves the receiver unchanged.
func (a *AutomationApplicationCollection) UnmarshalJSON(data []byte) error {
	type automationApplications AutomationApplicationCollection
	var v automationApplications
	if err := json.Unmarshal(data, &v); err != nil {
		return lib.ErrorWithOriginalResponse{}.ProcessError(data, err, []map[string]interface{}{})
	}

	*a = AutomationApplicationCollection(v)
	return nil
}

// ToSlice returns a new slice containing the resources as interface values.
func (a *AutomationApplicationCollection) ToSlice() *[]interface{} {
	ret := make([]interface{}, len(*a))
	for i, v := range *a {
		ret[i] = v
	}

	return &ret
}
