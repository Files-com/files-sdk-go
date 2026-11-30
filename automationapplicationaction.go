package files_sdk

import (
	"encoding/json"

	lib "github.com/Files-com/files-sdk-go/v3/lib"
)

// AutomationApplicationAction is a Files.com API resource.
type AutomationApplicationAction struct {
	// Application that provides the action.
	Application AutomationApplication `json:"application,omitempty" path:"application,omitempty" url:"application,omitempty"`
	// Stable action key within the application.
	Key string `json:"key,omitempty" path:"key,omitempty" url:"key,omitempty"`
	// Action display name.
	Name string `json:"name,omitempty" path:"name,omitempty" url:"name,omitempty"`
	// What the action does.
	Description string `json:"description,omitempty" path:"description,omitempty" url:"description,omitempty"`
	// Fingerprint of the action contract shown to the author.
	Fingerprint string `json:"fingerprint,omitempty" path:"fingerprint,omitempty" url:"fingerprint,omitempty"`
	// Normalized input fields.
	Fields []map[string]interface{} `json:"fields,omitempty" path:"fields,omitempty" url:"fields,omitempty"`
	// Normalized output schema.
	Output interface{} `json:"output,omitempty" path:"output,omitempty" url:"output,omitempty"`
	// HTTPS origins supported by this action.
	Origins []string `json:"origins,omitempty" path:"origins,omitempty" url:"origins,omitempty"`
	// Authentication types accepted by this action.
	Authentication []map[string]interface{} `json:"authentication,omitempty" path:"authentication,omitempty" url:"authentication,omitempty"`
}

// Identifier no path or id

// AutomationApplicationActionCollection is a list of AutomationApplicationAction resources.
type AutomationApplicationActionCollection []AutomationApplicationAction

// UnmarshalJSON decodes an API resource. A decoding error leaves the receiver unchanged.
func (a *AutomationApplicationAction) UnmarshalJSON(data []byte) error {
	type automationApplicationAction AutomationApplicationAction
	var v automationApplicationAction
	if err := json.Unmarshal(data, &v); err != nil {
		return lib.ErrorWithOriginalResponse{}.ProcessError(data, err, map[string]interface{}{})
	}

	*a = AutomationApplicationAction(v)
	return nil
}

// UnmarshalJSON decodes a list of API resources. A decoding error leaves the receiver unchanged.
func (a *AutomationApplicationActionCollection) UnmarshalJSON(data []byte) error {
	type automationApplicationActions AutomationApplicationActionCollection
	var v automationApplicationActions
	if err := json.Unmarshal(data, &v); err != nil {
		return lib.ErrorWithOriginalResponse{}.ProcessError(data, err, []map[string]interface{}{})
	}

	*a = AutomationApplicationActionCollection(v)
	return nil
}

// ToSlice returns a new slice containing the resources as interface values.
func (a *AutomationApplicationActionCollection) ToSlice() *[]interface{} {
	ret := make([]interface{}, len(*a))
	for i, v := range *a {
		ret[i] = v
	}

	return &ret
}
