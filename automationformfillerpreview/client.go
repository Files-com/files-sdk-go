// Package automation_form_filler_preview is the Files.com API client package for the files_sdk.AutomationFormFillerPreview model.
package automation_form_filler_preview

import (
	files_sdk "github.com/Files-com/files-sdk-go/v3"
	lib "github.com/Files-com/files-sdk-go/v3/lib"
)

// Client calls the AutomationFormFillerPreview API using its embedded Config.
type Client struct {
	files_sdk.Config
}

// Find calls GET /automation_form_filler_previews/{id}.
func (c *Client) Find(params files_sdk.AutomationFormFillerPreviewFindParams, opts ...files_sdk.RequestResponseOption) (automationFormFillerPreview files_sdk.AutomationFormFillerPreview, err error) {
	err = files_sdk.Resource(c.Config, lib.Resource{Method: "GET", Path: "/automation_form_filler_previews/{id}", Params: params, Entity: &automationFormFillerPreview}, opts...)
	return
}

// Find calls Client.Find using the default configuration.
func Find(params files_sdk.AutomationFormFillerPreviewFindParams, opts ...files_sdk.RequestResponseOption) (automationFormFillerPreview files_sdk.AutomationFormFillerPreview, err error) {
	return (&Client{}).Find(params, opts...)
}

// Create calls POST /automation_form_filler_previews.
func (c *Client) Create(params files_sdk.AutomationFormFillerPreviewCreateParams, opts ...files_sdk.RequestResponseOption) (automationFormFillerPreview files_sdk.AutomationFormFillerPreview, err error) {
	err = files_sdk.Resource(c.Config, lib.Resource{Method: "POST", Path: "/automation_form_filler_previews", Params: params, Entity: &automationFormFillerPreview}, opts...)
	return
}

// Create calls Client.Create using the default configuration.
func Create(params files_sdk.AutomationFormFillerPreviewCreateParams, opts ...files_sdk.RequestResponseOption) (automationFormFillerPreview files_sdk.AutomationFormFillerPreview, err error) {
	return (&Client{}).Create(params, opts...)
}
