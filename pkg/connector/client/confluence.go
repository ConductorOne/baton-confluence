package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/uhttp"
	"github.com/grpc-ecosystem/go-grpc-middleware/logging/zap/ctxzap"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// maxResults controls the page size for v2 API pagination (space
	// permissions, etc.). Per Atlassian docs, Confluence Cloud v2 API
	// maximum is 250. Previously 50.
	maxResults = 250
)

type RequestError struct {
	Status int
	URL    *url.URL
	Body   string
}

func (r *RequestError) Error() string {
	return fmt.Sprintf("confluence-connector: request error. Status: %d, Url: %s, Body: %s", r.Status, r.URL, r.Body)
}

// GRPCStatus maps auth failures to gRPC codes so callers (and status.FromError
// on wrapped errors) see PermissionDenied/Unauthenticated instead of Unknown.
// Other statuses keep the default Unknown code.
func (r *RequestError) GRPCStatus() *status.Status {
	switch r.Status {
	case http.StatusForbidden:
		return status.New(codes.PermissionDenied, r.Error())
	case http.StatusUnauthorized:
		return status.New(codes.Unauthenticated, r.Error())
	default:
		return status.New(codes.Unknown, r.Error())
	}
}

type ConfluenceClient struct {
	user    string
	apiKey  string
	apiBase *url.URL
	wrapper *uhttp.BaseHttpClient
}

// fallBackToHTTPS checks to domain and tacks on "https://" if no scheme is
// specified. This exists so that a user can override the scheme by including it
// in the passed "domain-url" config.
func fallBackToHTTPS(domain string) (*url.URL, error) {
	parsed, err := url.Parse(domain)
	if err != nil {
		return nil, err
	}
	if parsed.Scheme == "" {
		parsed, err = url.Parse(fmt.Sprintf("https://%s", domain))
		if err != nil {
			return nil, err
		}
	}
	return parsed, nil
}

func NewConfluenceClient(ctx context.Context, user, apiKey, domain string) (*ConfluenceClient, error) {
	apiBase, err := fallBackToHTTPS(domain)
	if err != nil {
		return nil, err
	}

	httpClient, err := uhttp.NewClient(ctx, uhttp.WithLogger(true, nil))
	if err != nil {
		return nil, err
	}

	return &ConfluenceClient{
		apiBase: apiBase,
		apiKey:  apiKey,
		user:    user,
		wrapper: uhttp.NewBaseHttpClient(httpClient),
	}, nil
}

func (c *ConfluenceClient) Verify(ctx context.Context) error {
	currentUserUrl, err := c.parse(CurrentUserUrlPath)
	if err != nil {
		return err
	}

	var response *ConfluenceUser
	_, err = c.get(ctx, currentUserUrl, &response)
	if err != nil {
		return err
	}

	currentUser := response.AccountId
	if currentUser == "" {
		return errors.New("failed to find new user")
	}

	return nil
}

// VerifyRbac validates credentials by hitting the v2 space-role-mode endpoint.
// Use this instead of Verify when the connector is configured for RBAC mode,
// as those credentials may only have access to the v2 API.
func (c *ConfluenceClient) VerifyRbac(ctx context.Context) error {
	spaceRoleModeUrl, err := c.parse(SpaceRoleModeUrlPath)
	if err != nil {
		return err
	}

	var response *SpaceRoleModeResponse
	_, err = c.get(ctx, spaceRoleModeUrl, &response)
	if err != nil {
		var reqErr *RequestError
		if errors.As(err, &reqErr) && reqErr.Status == http.StatusNotFound {
			return status.Error(codes.FailedPrecondition, "confluence-connector: RBAC is not supported on this Confluence instance (space-role-mode endpoint returned 404)")
		}
		return err
	}

	// Valid values: ROLES_TRANSITION, ROLES.
	// PRE_ROLE means the instance has the endpoint but RBAC has not been activated.
	// https://developer.atlassian.com/cloud/confluence/rest/v2/api-group-space-roles/#api-space-role-mode-get
	if response.Mode == "PRE_ROLES" {
		return status.Error(codes.FailedPrecondition, fmt.Sprintf("confluence-connector: space role mode is %q — RBAC is not enabled for this Confluence instance", response.Mode))
	}

	// space-role-mode can keep reporting ROLES even after the instance has
	// lost access to the RBAC data endpoints (e.g. a free/trial instance
	// whose beta access expired). Probe the actual space-roles endpoint so
	// Validate fails clearly here instead of mid-sync with a raw 404.
	if _, _, _, err := c.GetSpaceRoles(ctx, "", "", 1); err != nil {
		var reqErr *RequestError
		if errors.As(err, &reqErr) && reqErr.Status == http.StatusNotFound {
			return status.Error(codes.FailedPrecondition,
				"confluence-connector: RBAC data endpoints are unavailable (space-roles returned 404) — "+
					"this can happen when a trial or beta grant for RBAC has expired")
		}
		return err
	}

	return nil
}

func isThereAnotherPage(links ConfluenceLink) bool {
	return links.Next != ""
}

func (c *ConfluenceClient) GetGroups(
	ctx context.Context,
	pageToken string,
	pageSize int,
) (
	[]ConfluenceGroup,
	string,
	*v2.RateLimitDescription,
	error,
) {
	groupsUrl, err := c.parse(
		GroupsListUrlPath,
		withLimitAndOffset(pageToken, pageSize),
	)
	if err != nil {
		return nil, "", nil, err
	}

	var response *confluenceGroupList
	ratelimitData, err := c.get(ctx, groupsUrl, &response)
	if err != nil {
		return nil, "", ratelimitData, err
	}

	groups := response.Results

	if !isThereAnotherPage(response.Links) {
		return groups, "", ratelimitData, nil
	}

	token := incToken(pageToken, len(groups))

	return groups, token, ratelimitData, nil
}

func (c *ConfluenceClient) GetGroupMembers(
	ctx context.Context,
	pageToken string,
	pageSize int,
	groupId string,
) (
	[]ConfluenceUser,
	string,
	*v2.RateLimitDescription,
	error,
) {
	getUsersUrl, err := c.parse(
		fmt.Sprintf(getUsersByGroupIdUrlPath, groupId),
		withLimitAndOffset(pageToken, pageSize),
		withQueryParameters(map[string]interface{}{
			"expand": "operations",
		}),
	)
	if err != nil {
		return nil, "", nil, err
	}

	var response *confluenceUserList
	ratelimitData, err := c.get(ctx, getUsersUrl, &response)
	if err != nil {
		return nil, "", ratelimitData, err
	}

	users := response.Results

	if !isThereAnotherPage(response.Links) {
		return users, "", ratelimitData, nil
	}

	token := incToken(pageToken, len(users))

	return users, token, ratelimitData, nil
}

func (c *ConfluenceClient) AddUserToGroup(
	ctx context.Context,
	accountID string,
	groupId string,
) (*v2.RateLimitDescription, error) {
	getUsersUrl, err := c.parse(
		groupBaseUrlPath,
		withQueryParameters(map[string]interface{}{"groupId": groupId}),
	)
	if err != nil {
		return nil, err
	}

	bodyBytes, err := json.Marshal(
		AddUserToGroupRequestBody{
			AccountId: accountID,
		},
	)
	if err != nil {
		return nil, err
	}

	body := strings.NewReader(string(bodyBytes))
	ratelimitData, err := c.post(ctx, getUsersUrl, nil, body)
	if err != nil {
		return ratelimitData, err
	}
	return ratelimitData, nil
}

func (c *ConfluenceClient) RemoveUserFromGroup(
	ctx context.Context,
	accountID string,
	groupId string,
) (*v2.RateLimitDescription, error) {
	getUsersUrl, err := c.parse(
		groupBaseUrlPath,
		withQueryParameters(map[string]interface{}{
			"groupId":   groupId,
			"accountId": accountID,
		}),
	)
	if err != nil {
		return nil, err
	}

	ratelimitData, err := c.delete(ctx, getUsersUrl, nil)
	if err != nil {
		return ratelimitData, err
	}
	return ratelimitData, nil
}

func incToken(pageToken string, count int) string {
	token := strToInt(pageToken)

	token += count
	if token == 0 {
		return ""
	}

	return strconv.Itoa(token)
}

func strToInt(s string) int {
	i, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return i
}

// GetSpaces uses pagination to get a list of spaces from the global list.
func (c *ConfluenceClient) GetSpaces(
	ctx context.Context,
	pageSize int,
	paginationCursor string,
) (
	[]ConfluenceSpace,
	string,
	*v2.RateLimitDescription,
	error,
) {
	spacesListUrl, err := c.parse(
		SpacesListUrlPath,
		withPaginationCursor(pageSize, paginationCursor),
	)
	if err != nil {
		return nil, "", nil, err
	}

	var response *confluenceSpaceList
	ratelimitData, err := c.get(ctx, spacesListUrl, &response)
	if err != nil {
		return nil, "", ratelimitData, err
	}

	cursor := extractPaginationCursor(response.Links)
	spaces := response.Results

	return spaces, cursor, ratelimitData, nil
}

func (c *ConfluenceClient) ConfluenceSpaceOperations(
	ctx context.Context,
	cursor string,
	pageSize int,
	spaceId string,
) (
	[]ConfluenceSpaceOperation,
	string,
	*v2.RateLimitDescription,
	error,
) {
	logger := ctxzap.Extract(ctx)
	logger.Debug("fetching operations for space", zap.String("spaceId", spaceId))

	spaceUrl, err := c.parse(
		fmt.Sprintf(spacesGetUrlPath, spaceId),
		withQueryParameters(map[string]interface{}{"include-operations": true}),
		withPaginationCursor(pageSize, cursor),
	)

	if err != nil {
		return nil, "", nil, err
	}

	var response *ConfluenceSpace
	ratelimitData, err := c.get(ctx, spaceUrl, &response)
	if err != nil {
		return nil, "", ratelimitData, err
	}

	operations := make([]ConfluenceSpaceOperation, 0)
	operations = append(operations, response.Operations.Results...)

	nextToken := ""
	if response.Operations.Meta.HasMore {
		nextToken = response.Operations.Meta.Cursor
	}

	return operations, nextToken, ratelimitData, nil
}

func (c *ConfluenceClient) GetSpacePermissions(
	ctx context.Context,
	pageToken string,
	pageSize int,
	spaceId string,
) (
	[]ConfluenceSpacePermission,
	string,
	*v2.RateLimitDescription,
	error,
) {
	spacePermissionsListUrl, err := c.parse(
		fmt.Sprintf(SpacePermissionsListUrlPath, spaceId),
		withPaginationCursor(pageSize, pageToken),
	)
	if err != nil {
		return nil, "", nil, err
	}

	var response *ConfluenceSpacePermissionResponse
	ratelimitData, err := c.get(
		ctx,
		spacePermissionsListUrl,
		&response,
	)
	if err != nil {
		return nil, "", ratelimitData, err
	}
	cursor := extractPaginationCursor(response.Links)
	permissions := make([]ConfluenceSpacePermission, 0)
	permissions = append(permissions, response.Results...)

	return permissions, cursor, ratelimitData, nil
}

// getSubjectTypeFromPrincipalType map between ConductorOne representation and
// Confluence representation. It just so happens that the representations are
// the same, but I don't want to pass it straight along in case we get new
// principal types that aren't a 100% match.
func getSubjectTypeFromPrincipalType(principalType string) (string, error) {
	switch principalType {
	case "user":
		return "user", nil
	case "group":
		return "group", nil
	}
	return "", fmt.Errorf("principal type '%s' is not supported", principalType)
}

func (c *ConfluenceClient) AddSpacePermission(
	ctx context.Context,
	spaceName string,
	key string,
	target string,
	principalId string,
	principalType string,
) (
	*v2.RateLimitDescription,
	error,
) {
	spacePermissionsListUrl, err := c.parse(
		fmt.Sprintf(spacePermissionsCreateUrlPath, spaceName),
	)
	if err != nil {
		return nil, err
	}

	subjectType, err := getSubjectTypeFromPrincipalType(principalType)
	if err != nil {
		return nil, err
	}

	bodyBytes, err := json.Marshal(
		CreateSpacePermissionRequestBody{
			SpacePermissionSubject{
				Identifier: principalId,
				Type:       subjectType,
			},
			SpacePermissionOperation{
				Key:    key,
				Target: target,
			},
		},
	)
	if err != nil {
		return nil, err
	}

	body := strings.NewReader(string(bodyBytes))

	var response bool
	ratelimitData, err := c.post(
		ctx,
		spacePermissionsListUrl,
		&response,
		body,
	)
	if err != nil {
		return ratelimitData, err
	}

	return ratelimitData, nil
}

// findSpacePermission - There isn't a way to look up a permission by these
// fields, so we need to list _all_ permissions in order to find the permission.
func (c *ConfluenceClient) findSpacePermission(
	ctx context.Context,
	spaceId string,
	key string,
	target string,
	principalId string,
	principalType string,
) (
	*ConfluenceSpacePermission,
	*v2.RateLimitDescription,
	error,
) {
	// We need to list _all_ permissions in order to figure out the permission's ID.
	cursor := ""
	for {
		listPermissionsUrl, err := c.parse(
			fmt.Sprintf(
				SpacePermissionsListUrlPath,
				spaceId,
			),
			withPaginationCursor(maxResults, cursor),
		)
		if err != nil {
			return nil, nil, err
		}

		var response *ConfluenceSpacePermissionResponse
		ratelimitData, err := c.get(
			ctx,
			listPermissionsUrl,
			&response,
		)
		if err != nil {
			return nil, ratelimitData, err
		}
		for _, permission := range response.Results {
			if permission.Principal.Id == principalId &&
				permission.Principal.Type == principalType &&
				permission.Operation.Key == key &&
				permission.Operation.TargetType == target {
				return &permission, ratelimitData, nil
			}
		}
		cursor = extractPaginationCursor(response.Links)
		if cursor == "" {
			break
		}
	}

	return nil, nil, fmt.Errorf("space permission not found")
}

// findSpace - The v1 and v2 API are slightly different. The former uses "space
// key", which is like the URL slug for the space. The latter use plain ID.
func (c *ConfluenceClient) findSpace(
	ctx context.Context,
	spaceId string,
) (
	*ConfluenceSpace,
	*v2.RateLimitDescription,
	error,
) {
	getSpaceUrl, err := c.parse(
		fmt.Sprintf(
			spacesGetUrlPath,
			spaceId,
		),
	)
	if err != nil {
		return nil, nil, err
	}

	var response *ConfluenceSpace
	ratelimitData, err := c.get(
		ctx,
		getSpaceUrl,
		&response,
	)
	if err != nil {
		return nil, ratelimitData, err
	}
	return response, ratelimitData, nil
}

func (c *ConfluenceClient) RemoveSpacePermission(
	ctx context.Context,
	spaceId string,
	key string,
	target string,
	principalId string,
	principalType string,
) (
	*v2.RateLimitDescription,
	error,
) {
	permission, ratelimitData, err := c.findSpacePermission(
		ctx,
		spaceId,
		key,
		target,
		principalId,
		principalType,
	)

	if err != nil {
		return ratelimitData, err
	}

	space, ratelimitData, err := c.findSpace(ctx, spaceId)
	if err != nil {
		return ratelimitData, err
	}

	deletePermissionUrl, err := c.parse(
		fmt.Sprintf(
			spacePermissionsUpdateUrlPath,
			space.Key,
			permission.Id,
		),
	)
	if err != nil {
		return nil, err
	}

	var response bool
	ratelimitData, err = c.delete(
		ctx,
		deletePermissionUrl,
		&response,
	)
	if err != nil {
		return ratelimitData, err
	}

	return ratelimitData, nil
}

// extractPaginationCursor returns the query parameters from the "next" link in
// the list response.
func extractPaginationCursor(links ConfluenceLink) string {
	parsedUrl, err := url.Parse(links.Next)
	if err != nil {
		return ""
	}
	return parsedUrl.Query().Get("cursor")
}

// GetSpaceById fetches a single space by its ID.
func (c *ConfluenceClient) GetSpaceById(
	ctx context.Context,
	spaceId string,
) (*ConfluenceSpace, *v2.RateLimitDescription, error) {
	spaceUrl, err := c.parse(fmt.Sprintf(spacesGetUrlPath, spaceId))
	if err != nil {
		return nil, nil, err
	}
	var response ConfluenceSpace
	ratelimitData, err := c.get(ctx, spaceUrl, &response)
	if err != nil {
		return nil, ratelimitData, err
	}
	return &response, ratelimitData, nil
}

// GetSpaceRoles fetches space roles from the v2 API, optionally filtered by spaceId.
func (c *ConfluenceClient) GetSpaceRoles(
	ctx context.Context,
	spaceId string,
	cursor string,
	pageSize int,
) (
	[]SpaceRole,
	string,
	*v2.RateLimitDescription,
	error,
) {
	options := []Option{withPaginationCursor(pageSize, cursor)}
	if spaceId != "" {
		options = append(options, withQueryParameters(map[string]interface{}{"space-id": spaceId}))
	}

	spaceRolesUrl, err := c.parse(SpaceRolesUrlPath, options...)
	if err != nil {
		return nil, "", nil, err
	}

	var response *SpaceRolesResponse
	ratelimitData, err := c.get(ctx, spaceRolesUrl, &response)
	if err != nil {
		return nil, "", ratelimitData, err
	}

	nextCursor := extractPaginationCursor(response.Links)
	return response.Results, nextCursor, ratelimitData, nil
}

// GetSpaceRoleAssignments fetches role assignments for a given space.
// roleId, principalId, and principalType are optional filters; pass empty string to omit.
func (c *ConfluenceClient) GetSpaceRoleAssignments(
	ctx context.Context,
	spaceId string,
	roleId string,
	principalId string,
	principalType string,
	cursor string,
	pageSize int,
) (
	[]SpaceRoleAssignment,
	string,
	*v2.RateLimitDescription,
	error,
) {
	options := []Option{withPaginationCursor(pageSize, cursor)}
	if roleId != "" {
		options = append(options, withQueryParameters(map[string]interface{}{"role-id": roleId}))
	}
	if principalId != "" {
		options = append(options, withQueryParameters(map[string]interface{}{"principal-id": principalId}))
	}
	if principalType != "" {
		options = append(options, withQueryParameters(map[string]interface{}{"principal-type": principalType}))
	}

	assignmentsUrl, err := c.parse(
		fmt.Sprintf(SpaceRoleAssignmentsUrlPath, url.PathEscape(spaceId)),
		options...,
	)
	if err != nil {
		return nil, "", nil, err
	}

	var response *SpaceRoleAssignmentsResponse
	ratelimitData, err := c.get(ctx, assignmentsUrl, &response)
	if err != nil {
		return nil, "", ratelimitData, err
	}

	nextCursor := extractPaginationCursor(response.Links)
	return response.Results, nextCursor, ratelimitData, nil
}

// SetSpaceRoleAssignment adds role assignments for a space.
func (c *ConfluenceClient) SetSpaceRoleAssignment(
	ctx context.Context,
	spaceId string,
	assignments []SetSpaceRoleAssignmentRequest,
) (
	*v2.RateLimitDescription,
	error,
) {
	assignmentsUrl, err := c.parse(fmt.Sprintf(SpaceRoleAssignmentsUrlPath, url.PathEscape(spaceId)))
	if err != nil {
		return nil, err
	}

	bodyBytes, err := json.Marshal(assignments)
	if err != nil {
		return nil, err
	}

	body := strings.NewReader(string(bodyBytes))
	var response SpaceRoleAssignmentsResponse
	ratelimitData, err := c.post(ctx, assignmentsUrl, &response, body)
	if err != nil {
		return ratelimitData, err
	}
	return ratelimitData, nil
}

// GetUsersFromSearch There are no official, documented ways to get lists of
// users in Confluence. One way to get users is to issue a CQL search query with
// no conditions. The documentation mentions that queries return "up to 10k"
// users. So that may end up being a limitation of this approach.
func (c *ConfluenceClient) GetUsersFromSearch(
	ctx context.Context,
	pageToken string,
	pageSize int,
) (
	[]ConfluenceUser,
	string,
	*v2.RateLimitDescription,
	error,
) {
	getUsersUrl, err := c.parse(
		SearchUrlPath,
		withLimitAndOffset(pageToken, pageSize),
		withQueryParameters(map[string]interface{}{
			"cql":    "type=user",
			"expand": "operations",
		}),
	)
	if err != nil {
		return nil, "", nil, err
	}

	var response *ConfluenceSearchList
	ratelimitData, err := c.get(ctx, getUsersUrl, &response)
	if err != nil {
		return nil, "", ratelimitData, err
	}

	users := make([]ConfluenceUser, 0)
	for _, user := range response.Results {
		users = append(users, user.User)
	}

	// The only way we can tell that we've hit the end of the list is if we get
	// back fewer results than we asked for. If we get the last page but there
	// are `pageSize`, then `.List()` still has to fetch the blank next page.
	if len(users) < pageSize {
		return users, "", ratelimitData, nil
	}

	token := incToken(pageToken, len(users))
	return users, token, ratelimitData, nil
}
