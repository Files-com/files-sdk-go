package files_sdk

import (
	"encoding/json"
	"time"

	lib "github.com/Files-com/files-sdk-go/v3/lib"
)

// AutomationFormFillerPreview is a Files.com API resource.
type AutomationFormFillerPreview struct {
	// Form Filler inspection or preview ID.
	Id int64 `json:"id,omitempty" path:"id,omitempty" url:"id,omitempty"`
	// Workspace ID. `0` means the default workspace.
	WorkspaceId int64 `json:"workspace_id,omitempty" path:"workspace_id,omitempty" url:"workspace_id,omitempty"`
	// Operation: inspect or preview.
	Mode string `json:"mode,omitempty" path:"mode,omitempty" url:"mode,omitempty"`
	// Status: pending, processing, completed, or failed.
	Status string `json:"status,omitempty" path:"status,omitempty" url:"status,omitempty"`
	// Template format: docx, xlsx, or pdf.
	Format string `json:"format,omitempty" path:"format,omitempty" url:"format,omitempty"`
	// Placeholders and block tags with their document locations, or named PDF fields with their types, options, and maximum text lengths.
	Fields []map[string]interface{} `json:"fields,omitempty" path:"fields,omitempty" url:"fields,omitempty"`
	// Failure type and message.
	Error interface{} `json:"error,omitempty" path:"error,omitempty" url:"error,omitempty"`
	// Signed PDF preview URL valid for ten minutes.
	PreviewUrl string `json:"preview_url,omitempty" path:"preview_url,omitempty" url:"preview_url,omitempty"`
	// Creation time. Records and generated files expire after 24 hours.
	CreatedAt *time.Time `json:"created_at,omitempty" path:"created_at,omitempty" url:"created_at,omitempty"`
	// DOCX, XLSX, or PDF template file path.
	TemplateFile string `json:"template_file,omitempty" path:"template_file,omitempty" url:"template_file,omitempty"`
	// TransformScript mapping script. Required for PDF templates.
	MappingScript string `json:"mapping_script,omitempty" path:"mapping_script,omitempty" url:"mapping_script,omitempty"`
	// Flatten filled PDF fields.
	FlattenPdf *bool `json:"flatten_pdf,omitempty" path:"flatten_pdf,omitempty" url:"flatten_pdf,omitempty"`
	// Automatically size PDF text fields to fit their values.
	ShrinkPdfText *bool `json:"shrink_pdf_text,omitempty" path:"shrink_pdf_text,omitempty" url:"shrink_pdf_text,omitempty"`
}

// Identifier returns the resource ID.
func (a AutomationFormFillerPreview) Identifier() interface{} {
	return a.Id
}

// AutomationFormFillerPreviewCollection is a list of AutomationFormFillerPreview resources.
type AutomationFormFillerPreviewCollection []AutomationFormFillerPreview

// AutomationFormFillerPreviewModeEnum is a string value for mode.
// Enum lists the values documented by the API.
type AutomationFormFillerPreviewModeEnum string

// String returns the API parameter value.
func (u AutomationFormFillerPreviewModeEnum) String() string {
	return string(u)
}

// Enum returns the documented values keyed by their API strings.
func (u AutomationFormFillerPreviewModeEnum) Enum() map[string]AutomationFormFillerPreviewModeEnum {
	return map[string]AutomationFormFillerPreviewModeEnum{
		"inspect": AutomationFormFillerPreviewModeEnum("inspect"),
		"preview": AutomationFormFillerPreviewModeEnum("preview"),
	}
}

// AutomationFormFillerPreviewFindParams contains the request parameters for GET /automation_form_filler_previews/{id}.
type AutomationFormFillerPreviewFindParams struct {
	// Automation Form Filler Preview ID. Required; sent in the request path.
	Id int64 `url:"-,omitempty" json:"-,omitempty" path:"id"`
}

// AutomationFormFillerPreviewCreateParams contains the request parameters for POST /automation_form_filler_previews.
type AutomationFormFillerPreviewCreateParams struct {
	// Operation: inspect or preview. Values: inspect, preview. Required.
	Mode AutomationFormFillerPreviewModeEnum `url:"mode" json:"mode" path:"mode"`
	// DOCX, XLSX, or PDF template file path. Required.
	TemplateFile string `url:"template_file" json:"template_file" path:"template_file"`
	// TransformScript mapping script. Required for PDF templates.
	MappingScript string `url:"mapping_script,omitempty" json:"mapping_script,omitempty" path:"mapping_script"`
	// Flatten filled PDF fields.
	FlattenPdf *bool `url:"flatten_pdf,omitempty" json:"flatten_pdf,omitempty" path:"flatten_pdf"`
	// Automatically size PDF text fields to fit their values.
	ShrinkPdfText *bool `url:"shrink_pdf_text,omitempty" json:"shrink_pdf_text,omitempty" path:"shrink_pdf_text"`
}

// UnmarshalJSON decodes an API resource. A decoding error leaves the receiver unchanged.
func (a *AutomationFormFillerPreview) UnmarshalJSON(data []byte) error {
	type automationFormFillerPreview AutomationFormFillerPreview
	var v automationFormFillerPreview
	if err := json.Unmarshal(data, &v); err != nil {
		return lib.ErrorWithOriginalResponse{}.ProcessError(data, err, map[string]interface{}{})
	}

	*a = AutomationFormFillerPreview(v)
	return nil
}

// UnmarshalJSON decodes a list of API resources. A decoding error leaves the receiver unchanged.
func (a *AutomationFormFillerPreviewCollection) UnmarshalJSON(data []byte) error {
	type automationFormFillerPreviews AutomationFormFillerPreviewCollection
	var v automationFormFillerPreviews
	if err := json.Unmarshal(data, &v); err != nil {
		return lib.ErrorWithOriginalResponse{}.ProcessError(data, err, []map[string]interface{}{})
	}

	*a = AutomationFormFillerPreviewCollection(v)
	return nil
}

// ToSlice returns a new slice containing the resources as interface values.
func (a *AutomationFormFillerPreviewCollection) ToSlice() *[]interface{} {
	ret := make([]interface{}, len(*a))
	for i, v := range *a {
		ret[i] = v
	}

	return &ret
}
