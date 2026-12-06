package orchestration

import (
	"context"
	"fmt"

	"github.com/codefly-dev/cli/pkg/grpcendpoint"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/standards"
)

// GRPCTarget is the dialable endpoint returned by a running flow.
type GRPCTarget = grpcendpoint.Target

// GRPCEndpointTarget resolves a running service's gRPC endpoint as this run
// recorded it now — the host-native instance first, as GetAddressForEndpoint
// answers — with the transport its declaration asks for. A Connect endpoint is
// one too: a Connect server answers the gRPC protocol on the same listener
// (h2c in plaintext), which is the rule the hop's routing already holds — it
// sends a service's gRPC calls to its Connect endpoint (authority#31). An
// endpoint that serves another API is refused by name.
func (flow *Flow) GRPCEndpointTarget(ctx context.Context, module, service, endpoint string) (GRPCTarget, error) {
	if flow == nil || flow.SharedState == nil {
		return GRPCTarget{}, fmt.Errorf("cannot resolve %s/%s/%s: the run records no network state", module, service, endpoint)
	}
	unique := resources.ServiceUnique(module, service)
	mappings, ok := flow.SharedState.GetNetworkMappingsFromUnique(unique)
	if !ok {
		return GRPCTarget{}, fmt.Errorf("cannot resolve %s/%s: the run records no network mapping for %s", unique, endpoint, unique)
	}
	for _, mapping := range mappings {
		declared := mapping.GetEndpoint()
		if declared.GetName() != endpoint {
			continue
		}
		var secure bool
		switch declared.GetApi() {
		case standards.GRPC:
			secure = resources.IsGRPC(ctx, declared).GetSecured()
		case standards.CONNECT:
			secure = declared.GetApiDetails().GetHttp().GetSecured()
		default:
			return GRPCTarget{}, fmt.Errorf("%s/%s serves %q, which speaks neither gRPC nor Connect", unique, endpoint, declared.GetApi())
		}
		instance := reachableNetworkInstance(mapping.GetInstances())
		if instance == nil {
			return GRPCTarget{}, fmt.Errorf("%s/%s has no network instance recorded", unique, endpoint)
		}
		address := networkInstanceDialAddress(instance)
		if address == "" {
			return GRPCTarget{}, fmt.Errorf("%s/%s has no address recorded", unique, endpoint)
		}
		return GRPCTarget{Address: address, Secure: secure}, nil
	}
	return GRPCTarget{}, fmt.Errorf("%s declares no endpoint %s in this run", unique, endpoint)
}
