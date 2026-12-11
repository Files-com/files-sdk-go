# AutomationFormFillerPreview

`files_sdk.AutomationFormFillerPreview` is a Files.com API resource. Its client package is
`github.com/Files-com/files-sdk-go/v3/automationformfillerpreview`, named `automation_form_filler_preview`.

Each operation has a package function, which uses the default configuration, including the `FILES_API_KEY`
environment variable, and a `Client` method of the same name, which uses the client's embedded `Config`. The
examples run inside a function that returns an `error`, with these imports:

```go
import (
	"fmt"

	files_sdk "github.com/Files-com/files-sdk-go/v3"
	automation_form_filler_preview "github.com/Files-com/files-sdk-go/v3/automationformfillerpreview"
)
```

## Operations

### Find

`GET /automation_form_filler_previews/{id}`

Show Automation Form Filler Preview

```go
func (c *Client) Find(params files_sdk.AutomationFormFillerPreviewFindParams, opts ...files_sdk.RequestResponseOption) (automationFormFillerPreview files_sdk.AutomationFormFillerPreview, err error)
func Find(params files_sdk.AutomationFormFillerPreviewFindParams, opts ...files_sdk.RequestResponseOption) (automationFormFillerPreview files_sdk.AutomationFormFillerPreview, err error)
```

Parameters, `files_sdk.AutomationFormFillerPreviewFindParams`:

| Field | Go type | API name | Required | Description |
| --- | --- | --- | --- | --- |
| `Id` | `int64` | `id`, in the path | yes | Automation Form Filler Preview ID. |

Example:

```go
result, err := automation_form_filler_preview.Find(files_sdk.AutomationFormFillerPreviewFindParams{
	Id: 1,
})
if err != nil {
	return err
}
fmt.Println(result)
```

### Create

`POST /automation_form_filler_previews`

Create Automation Form Filler Preview

```go
func (c *Client) Create(params files_sdk.AutomationFormFillerPreviewCreateParams, opts ...files_sdk.RequestResponseOption) (automationFormFillerPreview files_sdk.AutomationFormFillerPreview, err error)
func Create(params files_sdk.AutomationFormFillerPreviewCreateParams, opts ...files_sdk.RequestResponseOption) (automationFormFillerPreview files_sdk.AutomationFormFillerPreview, err error)
```

Parameters, `files_sdk.AutomationFormFillerPreviewCreateParams`:

| Field | Go type | API name | Required | Description |
| --- | --- | --- | --- | --- |
| `Mode` | `files_sdk.AutomationFormFillerPreviewModeEnum` | `mode` | yes | Operation: inspect or preview. Values: `inspect`, `preview`. |
| `TemplateFile` | `string` | `template_file` | yes | DOCX, XLSX, or PDF template file path. |
| `MappingScript` | `string` | `mapping_script` | no | TransformScript mapping script. Required for PDF templates. |
| `FlattenPdf` | `*bool` | `flatten_pdf` | no | Flatten filled PDF fields. |
| `ShrinkPdfText` | `*bool` | `shrink_pdf_text` | no | Automatically size PDF text fields to fit their values. |

Example:

```go
result, err := automation_form_filler_preview.Create(files_sdk.AutomationFormFillerPreviewCreateParams{
	Mode:         "inspect",
	TemplateFile: "template_file",
})
if err != nil {
	return err
}
fmt.Println(result)
```

## Model

`files_sdk.AutomationFormFillerPreview` has these fields from the API schema:

| Field | Go type | JSON key | Description |
| --- | --- | --- | --- |
| `Id` | `int64` | `id` | Form Filler inspection or preview ID. |
| `WorkspaceId` | `int64` | `workspace_id` | Workspace ID. `0` means the default workspace. |
| `Mode` | `string` | `mode` | Operation: inspect or preview. |
| `Status` | `string` | `status` | Status: pending, processing, completed, or failed. |
| `Format` | `string` | `format` | Template format: docx, xlsx, or pdf. |
| `Fields` | `[]map[string]interface{}` | `fields` | Placeholders and block tags with their document locations, or named PDF fields with their types, options, and maximum text lengths. |
| `Error` | `interface{}` | `error` | Failure type and message. |
| `PreviewUrl` | `string` | `preview_url` | Signed PDF preview URL valid for ten minutes. |
| `CreatedAt` | `*time.Time` | `created_at` | Creation time. Records and generated files expire after 24 hours. |
| `TemplateFile` | `string` | `template_file` | DOCX, XLSX, or PDF template file path. |
| `MappingScript` | `string` | `mapping_script` | TransformScript mapping script. Required for PDF templates. |
| `FlattenPdf` | `*bool` | `flatten_pdf` | Flatten filled PDF fields. |
| `ShrinkPdfText` | `*bool` | `shrink_pdf_text` | Automatically size PDF text fields to fit their values. |
