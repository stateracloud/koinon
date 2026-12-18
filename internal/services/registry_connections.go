// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"
	"errors"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/stateracloud/koinon/internal/db/store"
	registryv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/registry/v1alpha1"
	"github.com/stateracloud/koinon/internal/gen/koinon/registry/v1alpha1/registryv1alpha1connect"
	"github.com/stateracloud/koinon/internal/registryconn"
)

// registryAPI is the RegistryConnectionService (ADR 0139 decision 9, #2005). Every call needs the admin role. The
// login is write-only: registryconn.Store seals it to the active gateway key at entry, and no response, log or
// audit record carries it.
type registryAPI struct{ s *Server }

var _ registryv1alpha1connect.RegistryConnectionServiceHandler = registryAPI{}

var registryFormatToProto = map[string]registryv1alpha1.RegistryFormat{
	"maven": registryv1alpha1.RegistryFormat_REGISTRY_FORMAT_MAVEN, "npm": registryv1alpha1.RegistryFormat_REGISTRY_FORMAT_NPM,
	"pypi": registryv1alpha1.RegistryFormat_REGISTRY_FORMAT_PYPI, "go": registryv1alpha1.RegistryFormat_REGISTRY_FORMAT_GO,
	"cargo": registryv1alpha1.RegistryFormat_REGISTRY_FORMAT_CARGO, "nuget": registryv1alpha1.RegistryFormat_REGISTRY_FORMAT_NUGET,
	"rubygems": registryv1alpha1.RegistryFormat_REGISTRY_FORMAT_RUBYGEMS, "composer": registryv1alpha1.RegistryFormat_REGISTRY_FORMAT_COMPOSER,
	"oci": registryv1alpha1.RegistryFormat_REGISTRY_FORMAT_OCI, "helm": registryv1alpha1.RegistryFormat_REGISTRY_FORMAT_HELM,
	"generic": registryv1alpha1.RegistryFormat_REGISTRY_FORMAT_GENERIC,
}

var loginSchemeToProto = map[string]registryv1alpha1.LoginScheme{
	registryconn.SchemeBasic:  registryv1alpha1.LoginScheme_LOGIN_SCHEME_BASIC,
	registryconn.SchemeBearer: registryv1alpha1.LoginScheme_LOGIN_SCHEME_BEARER,
}

func registryConnectionProto(c registryconn.Connection) *registryv1alpha1.RegistryConnection {
	formats := make([]registryv1alpha1.RegistryFormat, 0, len(c.Formats))
	for _, f := range c.Formats {
		formats = append(formats, registryFormatToProto[f])
	}
	out := &registryv1alpha1.RegistryConnection{
		Id: c.ID, Name: c.Name, Host: c.Host, Port: int32(c.Port), //nolint:gosec // the column bounds it to 1..65535
		PathPrefixes: c.PathPrefixes, Formats: formats, DownloadHosts: c.DownloadHosts, GoHosts: c.GoHosts,
		Placeholders: c.Placeholders, LoginScheme: loginSchemeToProto[c.Scheme], LoginUser: c.User, AgentIds: c.AgentIDs,
		CreatedAt: timestamppb.New(c.CreatedAt), UpdatedAt: timestamppb.New(c.UpdatedAt),
	}
	if c.LoginLostAt != nil {
		out.LoginLostAt = timestamppb.New(*c.LoginLostAt)
	}
	return out
}

// registryInput maps what the admin entered. An unknown format or scheme is refused.
func registryInput(in *registryv1alpha1.RegistryConnectionInput) (registryconn.Input, error) {
	if in == nil {
		return registryconn.Input{}, connect.NewError(connect.CodeInvalidArgument, "connection is required")
	}
	out := registryconn.Input{
		Name: in.GetName(), Host: in.GetHost(), Port: int(in.GetPort()), PathPrefixes: in.GetPathPrefixes(),
		DownloadHosts: in.GetDownloadHosts(), GoHosts: in.GetGoHosts(), Placeholders: in.GetPlaceholders(),
		User: in.GetLoginUser(), Secret: in.GetLoginSecret(),
	}
	for _, f := range in.GetFormats() {
		name := ""
		for k, v := range registryFormatToProto {
			if v == f {
				name = k
			}
		}
		if name == "" {
			return out, connect.NewError(connect.CodeInvalidArgument, "formats holds an unknown format")
		}
		out.Formats = append(out.Formats, name)
	}
	switch in.GetLoginScheme() {
	case registryv1alpha1.LoginScheme_LOGIN_SCHEME_BASIC:
		out.Scheme = registryconn.SchemeBasic
	case registryv1alpha1.LoginScheme_LOGIN_SCHEME_BEARER:
		out.Scheme = registryconn.SchemeBearer
	default:
		return out, connect.NewError(connect.CodeInvalidArgument, "login_scheme must be BASIC or BEARER")
	}
	return out, nil
}

// caller authorizes an admin call and checks the store is wired.
func (a registryAPI) caller(ctx context.Context, orgID string) (caller, error) {
	c, err := authorize(ctx, orgID, store.OrgRoleAdmin)
	if err != nil {
		return caller{}, err
	}
	if a.s.registryConns == nil {
		return caller{}, connect.NewError(connect.CodeUnimplemented, "registry connections are not configured")
	}
	return c, nil
}

// registryPortCheck is the platform-scope part of a create or an update (platformAdminRPCs): a port other than 443
// needs the platform admin (ADR 0139 decision 3). It runs before the org check and before anything is read, and it
// reports whether the caller passed it.
func registryPortCheck(ctx context.Context, c *registryv1alpha1.RegistryConnectionInput) (platformAdmin bool, err error) {
	if p := c.GetPort(); p == 0 || p == registryconn.DefaultPort {
		return false, nil
	}
	if _, err := requirePlatformAdmin(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// registryError maps the errors of the store. Their messages are safe to show and never quote a login.
func (a registryAPI) registryError(err error) error {
	var inv *registryconn.InvalidError
	switch {
	case errors.As(err, &inv):
		return connect.NewError(connect.CodeInvalidArgument, inv.Msg)
	case errors.Is(err, registryconn.ErrPlatformAdmin):
		return connect.NewError(connect.CodePermissionDenied, err.Error())
	case errors.Is(err, registryconn.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, "registry connection not found")
	case errors.Is(err, registryconn.ErrAgentNotFound):
		return connect.NewError(connect.CodeNotFound, "agent not found")
	case errors.Is(err, registryconn.ErrExists):
		return connect.NewError(connect.CodeAlreadyExists, err.Error())
	case errors.Is(err, registryconn.ErrNoGatewayKey):
		return connect.NewError(connect.CodeUnavailable, err.Error())
	}
	return a.s.dbError(err, "registry connection")
}

// ListRegistryConnections implements RegistryConnectionService. Admins and owners.
func (a registryAPI) ListRegistryConnections(ctx context.Context, req *registryv1alpha1.ListRegistryConnectionsRequest) (*registryv1alpha1.ListRegistryConnectionsResponse, error) {
	c, err := a.caller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	list, err := a.s.registryConns.List(ctx, c.org)
	if err != nil {
		return nil, a.registryError(err)
	}
	out := &registryv1alpha1.ListRegistryConnectionsResponse{Connections: make([]*registryv1alpha1.RegistryConnection, 0, len(list))}
	for _, rc := range list {
		out.Connections = append(out.Connections, registryConnectionProto(rc))
	}
	return out, nil
}

// CreateRegistryConnection implements RegistryConnectionService. Admins and owners; a port other than 443 needs
// the platform admin.
func (a registryAPI) CreateRegistryConnection(ctx context.Context, req *registryv1alpha1.CreateRegistryConnectionRequest) (*registryv1alpha1.CreateRegistryConnectionResponse, error) {
	platformAdmin, err := registryPortCheck(ctx, req.GetConnection())
	if err != nil {
		return nil, err
	}
	c, err := a.caller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	in, err := registryInput(req.GetConnection())
	if err != nil {
		return nil, err
	}
	rc, err := a.s.registryConns.Create(requestCtx(ctx), c.org, c.auditActor(), c.p.UserID, platformAdmin, in)
	if err != nil {
		return nil, a.registryError(err)
	}
	return &registryv1alpha1.CreateRegistryConnectionResponse{Connection: registryConnectionProto(rc)}, nil
}

// UpdateRegistryConnection implements RegistryConnectionService. Admins and owners; a port other than 443 needs
// the platform admin.
func (a registryAPI) UpdateRegistryConnection(ctx context.Context, req *registryv1alpha1.UpdateRegistryConnectionRequest) (*registryv1alpha1.UpdateRegistryConnectionResponse, error) {
	platformAdmin, err := registryPortCheck(ctx, req.GetConnection())
	if err != nil {
		return nil, err
	}
	c, err := a.caller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	in, err := registryInput(req.GetConnection())
	if err != nil {
		return nil, err
	}
	rc, err := a.s.registryConns.Update(requestCtx(ctx), c.org, c.auditActor(), req.GetId(), platformAdmin, in)
	if err != nil {
		return nil, a.registryError(err)
	}
	return &registryv1alpha1.UpdateRegistryConnectionResponse{Connection: registryConnectionProto(rc)}, nil
}

// DeleteRegistryConnection implements RegistryConnectionService. Admins and owners.
func (a registryAPI) DeleteRegistryConnection(ctx context.Context, req *registryv1alpha1.DeleteRegistryConnectionRequest) (*registryv1alpha1.DeleteRegistryConnectionResponse, error) {
	c, err := a.caller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	if err := a.s.registryConns.Delete(requestCtx(ctx), c.org, c.auditActor(), req.GetId()); err != nil {
		return nil, a.registryError(err)
	}
	return &registryv1alpha1.DeleteRegistryConnectionResponse{}, nil
}

// GrantRegistryConnection implements RegistryConnectionService. Admins and owners.
func (a registryAPI) GrantRegistryConnection(ctx context.Context, req *registryv1alpha1.GrantRegistryConnectionRequest) (*registryv1alpha1.GrantRegistryConnectionResponse, error) {
	c, err := a.caller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	if err := a.s.registryConns.Grant(requestCtx(ctx), c.org, c.auditActor(), c.p.UserID, req.GetId(), req.GetAgentId()); err != nil {
		return nil, a.registryError(err)
	}
	return &registryv1alpha1.GrantRegistryConnectionResponse{}, nil
}

// RevokeRegistryConnection implements RegistryConnectionService. Admins and owners.
func (a registryAPI) RevokeRegistryConnection(ctx context.Context, req *registryv1alpha1.RevokeRegistryConnectionRequest) (*registryv1alpha1.RevokeRegistryConnectionResponse, error) {
	c, err := a.caller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	if err := a.s.registryConns.Revoke(requestCtx(ctx), c.org, c.auditActor(), req.GetId(), req.GetAgentId()); err != nil {
		return nil, a.registryError(err)
	}
	return &registryv1alpha1.RevokeRegistryConnectionResponse{}, nil
}
