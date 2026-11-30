# AutomationApplicationAction

`files_sdk.AutomationApplicationAction` is a Files.com API resource. Its client package is
`github.com/Files-com/files-sdk-go/v3/automationapplicationaction`, named `automation_application_action`.

This package has no API operations of its own.

## Model

`files_sdk.AutomationApplicationAction` has these fields from the API schema:

| Field | Go type | JSON key | Description |
| --- | --- | --- | --- |
| `Application` | `files_sdk.AutomationApplication` | `application` | Application that provides the action. |
| `Key` | `string` | `key` | Stable action key within the application. |
| `Name` | `string` | `name` | Action display name. |
| `Description` | `string` | `description` | What the action does. |
| `Fingerprint` | `string` | `fingerprint` | Fingerprint of the action contract shown to the author. |
| `Fields` | `[]map[string]interface{}` | `fields` | Normalized input fields. |
| `Output` | `interface{}` | `output` | Normalized output schema. |
| `Origins` | `[]string` | `origins` | HTTPS origins supported by this action. |
| `Authentication` | `[]map[string]interface{}` | `authentication` | Authentication types accepted by this action. |
