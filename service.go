package pluginsdk

import (
	"context"
	"time"

	extensionv1 "github.com/7K-Inari/inari-api/contract/extension/v1"
	pluginv1 "github.com/7K-Inari/inari-api/gen/go/inari/plugin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// grpcService adapts a Plugin to the pluginv1 gRPC contract.
type grpcService struct {
	pluginv1.UnimplementedPluginContractServiceServer
	p *Plugin
}

// NewGRPCService exposes the plugin as the pluginv1 gRPC service. It is used
// by Serve internally and by testkit for in-process testing.
func NewGRPCService(p *Plugin) pluginv1.PluginContractServiceServer {
	return &grpcService{p: p}
}

func (s *grpcService) GetInfo(_ context.Context, _ *pluginv1.GetInfoRequest) (*pluginv1.GetInfoResponse, error) {
	declared := s.p.AuthMethods()
	if err := ValidateAuthMethods(declared); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	methods := make([]*pluginv1.AuthMethod, 0, len(declared))
	for _, m := range declared {
		methods = append(methods, m.Proto())
	}
	return &pluginv1.GetInfoResponse{
		Info: &pluginv1.PluginInfo{
			Name:       s.p.info.Name,
			Version:    s.p.info.Version,
			ApiVersion: extensionv1.BackendContractV1,
		},
		AuthMethods: methods,
	}, nil
}

func (s *grpcService) GetCapabilities(_ context.Context, _ *pluginv1.GetCapabilitiesRequest) (*pluginv1.GetCapabilitiesResponse, error) {
	actions := s.p.Actions()
	out := make([]*pluginv1.Action, 0, len(actions))
	for _, a := range actions {
		out = append(out, &pluginv1.Action{
			Name:         a.Name,
			Description:  a.Description,
			InputSchema:  a.InputSchema,
			OutputSchema: a.OutputSchema,
		})
	}
	return &pluginv1.GetCapabilitiesResponse{Actions: out}, nil
}

func (s *grpcService) Invoke(ctx context.Context, req *pluginv1.InvokeRequest) (invokeResp *pluginv1.InvokeResponse, invokeErr error) {
	started := time.Now()
	defer func() {
		s.p.metrics.observeInvocation(ctx, s.p.info.Name, req.GetAction(), time.Since(started), invokeResp, invokeErr)
	}()

	ac := AuthContextFromProto(req.GetAuthContext())
	if err := ac.Validate(); err != nil {
		return &pluginv1.InvokeResponse{Error: ProtoError(err)}, nil
	}
	action, ok := s.p.action(req.GetAction())
	if !ok {
		return &pluginv1.InvokeResponse{
			Error: ProtoError(Errorf(CodeNotFound, "action %q not found", req.GetAction())),
		}, nil
	}
	md, _ := metadata.FromIncomingContext(ctx)
	conn := connectionFromMetadata(md)
	if declared := s.p.AuthMethods(); len(declared) > 0 {
		method, err := conn.resolveAgainst(declared)
		if err != nil {
			return &pluginv1.InvokeResponse{Error: ProtoError(err)}, nil
		}
		conn.AuthMethod = method
	}
	ctx = ContextWithAuth(ctx, ac)
	ctx = ContextWithConnection(ctx, conn)
	resp, err := action.Handler(ctx, &Request{Payload: req.GetPayload(), RequestID: req.GetRequestId()})
	if err != nil {
		return &pluginv1.InvokeResponse{Error: ProtoError(err)}, nil
	}
	if resp == nil {
		return &pluginv1.InvokeResponse{
			Error: ProtoError(Errorf(CodeInternal, "action %q returned a nil response", req.GetAction())),
		}, nil
	}
	return &pluginv1.InvokeResponse{Result: resp.Result}, nil
}

func (s *grpcService) HealthCheck(ctx context.Context, _ *pluginv1.HealthCheckRequest) (*pluginv1.HealthCheckResponse, error) {
	if s.p.health == nil {
		return &pluginv1.HealthCheckResponse{Status: pluginv1.HealthCheckResponse_SERVING_STATUS_SERVING}, nil
	}
	serving, msg := s.p.health.Health(ctx)
	status := pluginv1.HealthCheckResponse_SERVING_STATUS_NOT_SERVING
	if serving {
		status = pluginv1.HealthCheckResponse_SERVING_STATUS_SERVING
	}
	return &pluginv1.HealthCheckResponse{Status: status, Message: msg}, nil
}

// InitPlugin runs the plugin's OnInit hook. Called by Serve before the plugin
// starts accepting RPCs.
func InitPlugin(ctx context.Context, p *Plugin) error {
	if p.hooks == nil {
		return nil
	}
	return p.hooks.OnInit(ctx)
}

// ShutdownPlugin runs the plugin's OnShutdown hook. Called by Serve on
// graceful termination.
func ShutdownPlugin(ctx context.Context, p *Plugin) error {
	if p.hooks == nil {
		return nil
	}
	return p.hooks.OnShutdown(ctx)
}
