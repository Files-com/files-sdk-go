package files_sdk

import (
	"encoding/json"
	"time"

	lib "github.com/Files-com/files-sdk-go/v3/lib"
)

// ApplicationConnection is a Files.com API resource.
type ApplicationConnection struct {
	// Connection ID.
	Id int64 `json:"id,omitempty" path:"id,omitempty" url:"id,omitempty"`
	// Workspace that owns this connection.
	WorkspaceId int64 `json:"workspace_id,omitempty" path:"workspace_id,omitempty" url:"workspace_id,omitempty"`
	// Connection display name.
	Name string `json:"name,omitempty" path:"name,omitempty" url:"name,omitempty"`
	// Application key from the Automation applications list.
	ApplicationKey string `json:"application_key,omitempty" path:"application_key,omitempty" url:"application_key,omitempty"`
	// HTTPS origin for this connection.
	Origin string `json:"origin,omitempty" path:"origin,omitempty" url:"origin,omitempty"`
	// ID of the credential in the Secret Store, if the connection uses a credential.
	SecretId int64 `json:"secret_id,omitempty" path:"secret_id,omitempty" url:"secret_id,omitempty"`
	// Current credential type and placement, without the secret value.
	Authentication interface{} `json:"authentication,omitempty" path:"authentication,omitempty" url:"authentication,omitempty"`
	// Time the connection was created.
	CreatedAt *time.Time `json:"created_at,omitempty" path:"created_at,omitempty" url:"created_at,omitempty"`
	// Time the connection was updated.
	UpdatedAt *time.Time `json:"updated_at,omitempty" path:"updated_at,omitempty" url:"updated_at,omitempty"`
}

// Identifier returns the resource ID.
func (a ApplicationConnection) Identifier() interface{} {
	return a.Id
}

// ApplicationConnectionCollection is a list of ApplicationConnection resources.
type ApplicationConnectionCollection []ApplicationConnection

// ApplicationConnectionListParams contains the request parameters for GET /application_connections.
type ApplicationConnectionListParams struct {
	// If set, sort records by the specified field in either `asc` or `desc` direction. Valid fields are `workspace_id`, `name` or `application_key`.
	SortBy interface{} `url:"sort_by,omitempty" json:"sort_by,omitempty" path:"sort_by"`
	// If set, return records where the specified field is equal to the supplied value. Valid fields are `workspace_id` and `application_key`. Valid field combinations are `[ workspace_id, application_key ]`.
	Filter interface{} `url:"filter,omitempty" json:"filter,omitempty" path:"filter"`
	// If set, return records where the specified field is prefixed by the supplied value. Valid fields are `application_key`.
	FilterPrefix interface{} `url:"filter_prefix,omitempty" json:"filter_prefix,omitempty" path:"filter_prefix"`
	// ListParams controls cursor-based pagination: PerPage and Cursor are sent to the API, and MaxPages, which is not sent, limits the number of pages requested when positive; zero allows all pages.
	ListParams
}

// ApplicationConnectionFindParams contains the request parameters for GET /application_connections/{id}.
type ApplicationConnectionFindParams struct {
	// Application Connection ID. Required; sent in the request path.
	Id int64 `url:"-,omitempty" json:"-,omitempty" path:"id"`
}

// ApplicationConnectionCreateParams contains the request parameters for POST /application_connections.
type ApplicationConnectionCreateParams struct {
	// Connection display name. Required.
	Name string `url:"name" json:"name" path:"name"`
	// ID of the credential in the Secret Store, if the connection uses a credential.
	SecretId int64 `url:"secret_id,omitempty" json:"secret_id,omitempty" path:"secret_id"`
	// Application key from the Automation applications list. Required.
	ApplicationKey string `url:"application_key" json:"application_key" path:"application_key"`
	// HTTPS origin for this connection. Required.
	Origin string `url:"origin" json:"origin" path:"origin"`
	// Workspace that owns this connection.
	WorkspaceId int64 `url:"workspace_id,omitempty" json:"workspace_id,omitempty" path:"workspace_id"`
}

// ApplicationConnectionUpdateParams contains the request parameters for PATCH /application_connections/{id}.
type ApplicationConnectionUpdateParams struct {
	// Application Connection ID. Required; sent in the request path.
	Id int64 `url:"-,omitempty" json:"-,omitempty" path:"id"`
	// Connection display name.
	Name string `url:"name,omitempty" json:"name,omitempty" path:"name"`
	// ID of the credential in the Secret Store, if the connection uses a credential.
	SecretId int64 `url:"secret_id,omitempty" json:"secret_id,omitempty" path:"secret_id"`
}

// ApplicationConnectionDeleteParams contains the request parameters for DELETE /application_connections/{id}.
type ApplicationConnectionDeleteParams struct {
	// Application Connection ID. Required; sent in the request path.
	Id int64 `url:"-,omitempty" json:"-,omitempty" path:"id"`
}

// UnmarshalJSON decodes an API resource. A decoding error leaves the receiver unchanged.
func (a *ApplicationConnection) UnmarshalJSON(data []byte) error {
	type applicationConnection ApplicationConnection
	var v applicationConnection
	if err := json.Unmarshal(data, &v); err != nil {
		return lib.ErrorWithOriginalResponse{}.ProcessError(data, err, map[string]interface{}{})
	}

	*a = ApplicationConnection(v)
	return nil
}

// UnmarshalJSON decodes a list of API resources. A decoding error leaves the receiver unchanged.
func (a *ApplicationConnectionCollection) UnmarshalJSON(data []byte) error {
	type applicationConnections ApplicationConnectionCollection
	var v applicationConnections
	if err := json.Unmarshal(data, &v); err != nil {
		return lib.ErrorWithOriginalResponse{}.ProcessError(data, err, []map[string]interface{}{})
	}

	*a = ApplicationConnectionCollection(v)
	return nil
}

// ToSlice returns a new slice containing the resources as interface values.
func (a *ApplicationConnectionCollection) ToSlice() *[]interface{} {
	ret := make([]interface{}, len(*a))
	for i, v := range *a {
		ret[i] = v
	}

	return &ret
}
