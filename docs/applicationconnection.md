# ApplicationConnection

`files_sdk.ApplicationConnection` is a Files.com API resource. Its client package is
`github.com/Files-com/files-sdk-go/v3/applicationconnection`, named `application_connection`.

Each operation has a package function, which uses the default configuration, including the `FILES_API_KEY`
environment variable, and a `Client` method of the same name, which uses the client's embedded `Config`. The
examples run inside a function that returns an `error`, with these imports:

```go
import (
	"fmt"

	files_sdk "github.com/Files-com/files-sdk-go/v3"
	application_connection "github.com/Files-com/files-sdk-go/v3/applicationconnection"
)
```

## Operations

### List

`GET /application_connections`

List Application Connections

```go
func (c *Client) List(params files_sdk.ApplicationConnectionListParams, opts ...files_sdk.RequestResponseOption) (*Iter, error)
func List(params files_sdk.ApplicationConnectionListParams, opts ...files_sdk.RequestResponseOption) (*Iter, error)
```

Returns this package's `*Iter`, which requests pages as iteration reaches them. `Iter.All()` yields `files_sdk.ApplicationConnection` values, each with a nil error, followed by the error that stops the listing, if any.

Parameters, `files_sdk.ApplicationConnectionListParams`:

| Field | Go type | API name | Required | Description |
| --- | --- | --- | --- | --- |
| `SortBy` | `interface{}` | `sort_by` | no | If set, sort records by the specified field in either `asc` or `desc` direction. Valid fields are `workspace_id`, `name` or `application_key`. |
| `Filter` | `interface{}` | `filter` | no | If set, return records where the specified field is equal to the supplied value. Valid fields are `workspace_id` and `application_key`. Valid field combinations are `[ workspace_id, application_key ]`. |
| `FilterPrefix` | `interface{}` | `filter_prefix` | no | If set, return records where the specified field is prefixed by the supplied value. Valid fields are `application_key`. |
| `PerPage` | `int64` | `per_page` | no | From the embedded `files_sdk.ListParams`: requests the number of results per page. Zero uses the API default. |
| `Cursor` | `string` | `cursor` | no | From the embedded `files_sdk.ListParams`: starts the listing at an API cursor. Empty starts at the first page. |
| `MaxPages` | `int64` | not sent | no | From the embedded `files_sdk.ListParams`. Its tags send nothing to the API. |

Example:

```go
it, err := application_connection.List(files_sdk.ApplicationConnectionListParams{})
if err != nil {
	return err
}
for item, err := range it.All() {
	if err != nil {
		return err
	}
	fmt.Println(item)
}
```

### Find

`GET /application_connections/{id}`

Show Application Connection

```go
func (c *Client) Find(params files_sdk.ApplicationConnectionFindParams, opts ...files_sdk.RequestResponseOption) (applicationConnection files_sdk.ApplicationConnection, err error)
func Find(params files_sdk.ApplicationConnectionFindParams, opts ...files_sdk.RequestResponseOption) (applicationConnection files_sdk.ApplicationConnection, err error)
```

Parameters, `files_sdk.ApplicationConnectionFindParams`:

| Field | Go type | API name | Required | Description |
| --- | --- | --- | --- | --- |
| `Id` | `int64` | `id`, in the path | yes | Application Connection ID. |

Example:

```go
result, err := application_connection.Find(files_sdk.ApplicationConnectionFindParams{
	Id: 1,
})
if err != nil {
	return err
}
fmt.Println(result)
```

### Create

`POST /application_connections`

Create Application Connection

```go
func (c *Client) Create(params files_sdk.ApplicationConnectionCreateParams, opts ...files_sdk.RequestResponseOption) (applicationConnection files_sdk.ApplicationConnection, err error)
func Create(params files_sdk.ApplicationConnectionCreateParams, opts ...files_sdk.RequestResponseOption) (applicationConnection files_sdk.ApplicationConnection, err error)
```

Parameters, `files_sdk.ApplicationConnectionCreateParams`:

| Field | Go type | API name | Required | Description |
| --- | --- | --- | --- | --- |
| `Name` | `string` | `name` | yes | Connection display name. |
| `SecretId` | `int64` | `secret_id` | no | ID of the credential in the Secret Store, if the connection uses a credential. |
| `ApplicationKey` | `string` | `application_key` | yes | Application key from the Automation applications list. |
| `Origin` | `string` | `origin` | yes | HTTPS origin for this connection. |
| `WorkspaceId` | `int64` | `workspace_id` | no | Workspace that owns this connection. |

Example:

```go
result, err := application_connection.Create(files_sdk.ApplicationConnectionCreateParams{
	Name:           "example",
	ApplicationKey: "example",
	Origin:         "example",
})
if err != nil {
	return err
}
fmt.Println(result)
```

### Update

`PATCH /application_connections/{id}`

Update Application Connection

```go
func (c *Client) Update(params files_sdk.ApplicationConnectionUpdateParams, opts ...files_sdk.RequestResponseOption) (applicationConnection files_sdk.ApplicationConnection, err error)
func Update(params files_sdk.ApplicationConnectionUpdateParams, opts ...files_sdk.RequestResponseOption) (applicationConnection files_sdk.ApplicationConnection, err error)
func (c *Client) UpdateWithMap(params map[string]interface{}, opts ...files_sdk.RequestResponseOption) (applicationConnection files_sdk.ApplicationConnection, err error)
func UpdateWithMap(params map[string]interface{}, opts ...files_sdk.RequestResponseOption) (applicationConnection files_sdk.ApplicationConnection, err error)
```

`UpdateWithMap` takes the parameters as a map keyed by their API names, path parameters
included. Unlike optional struct fields, explicit zero values in the map are sent.

Parameters, `files_sdk.ApplicationConnectionUpdateParams`:

| Field | Go type | API name | Required | Description |
| --- | --- | --- | --- | --- |
| `Id` | `int64` | `id`, in the path | yes | Application Connection ID. |
| `Name` | `string` | `name` | no | Connection display name. |
| `SecretId` | `int64` | `secret_id` | no | ID of the credential in the Secret Store, if the connection uses a credential. |

Example:

```go
result, err := application_connection.Update(files_sdk.ApplicationConnectionUpdateParams{
	Id: 1,
})
if err != nil {
	return err
}
fmt.Println(result)
```

With a map:

```go
result, err := application_connection.UpdateWithMap(map[string]interface{}{
	"id": 1,
})
if err != nil {
	return err
}
fmt.Println(result)
```

### Delete

`DELETE /application_connections/{id}`

Delete Application Connection

```go
func (c *Client) Delete(params files_sdk.ApplicationConnectionDeleteParams, opts ...files_sdk.RequestResponseOption) (err error)
func Delete(params files_sdk.ApplicationConnectionDeleteParams, opts ...files_sdk.RequestResponseOption) (err error)
```

Parameters, `files_sdk.ApplicationConnectionDeleteParams`:

| Field | Go type | API name | Required | Description |
| --- | --- | --- | --- | --- |
| `Id` | `int64` | `id`, in the path | yes | Application Connection ID. |

Example:

```go
err := application_connection.Delete(files_sdk.ApplicationConnectionDeleteParams{
	Id: 1,
})
if err != nil {
	return err
}
```

## Model

`files_sdk.ApplicationConnection` has these fields from the API schema:

| Field | Go type | JSON key | Description |
| --- | --- | --- | --- |
| `Id` | `int64` | `id` | Connection ID. |
| `WorkspaceId` | `int64` | `workspace_id` | Workspace that owns this connection. |
| `Name` | `string` | `name` | Connection display name. |
| `ApplicationKey` | `string` | `application_key` | Application key from the Automation applications list. |
| `Origin` | `string` | `origin` | HTTPS origin for this connection. |
| `SecretId` | `int64` | `secret_id` | ID of the credential in the Secret Store, if the connection uses a credential. |
| `Authentication` | `interface{}` | `authentication` | Current credential type and placement, without the secret value. |
| `CreatedAt` | `*time.Time` | `created_at` | Time the connection was created. |
| `UpdatedAt` | `*time.Time` | `updated_at` | Time the connection was updated. |
