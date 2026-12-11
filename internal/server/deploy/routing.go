package deploy

import (
	"context"
	"fmt"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/cobaltfile"
	"github.com/heyblueteam/cobalt/internal/server/routing"
	"github.com/heyblueteam/cobalt/internal/server/store"
)

// RouteManager is the routing state-machine surface used by deployment.
// *routing.Manager satisfies it without an adapter.
type RouteManager interface {
	Cutover(context.Context, routing.CutoverRequest) (routing.CutoverResult, error)
}

var _ RouteManager = (*routing.Manager)(nil)

// RouteTarget derives the canonical immutable route target for a deployment.
// It is exported for API migration, which must seed stable routing from the
// exact same resolved cobaltfile mapping as the deploy path.
func RouteTarget(project store.Project, dep store.Deployment, cf *cobaltfile.Cobaltfile) (routerproto.TargetV1, error) {
	return routeTarget(project, dep, cf)
}

// routeTarget translates the public web service into the immutable target
// identity consumed by the routing state machine.
func routeTarget(project store.Project, dep store.Deployment, cf *cobaltfile.Cobaltfile) (routerproto.TargetV1, error) {
	web, ok := cf.Services["web"]
	if !ok || web.ExposedInternally {
		return routerproto.TargetV1{Kind: routerproto.TargetNone}, nil
	}

	target := routerproto.TargetV1{
		ProjectID:        project.ID,
		ProjectName:      project.Name,
		DeploymentID:     dep.ID,
		DeploymentNumber: dep.Number,
	}
	switch web.Type {
	case cobaltfile.TypeContainer:
		if web.Port < 1 || web.Port > 65535 {
			return routerproto.TargetV1{}, fmt.Errorf("deploy: invalid public web port %d", web.Port)
		}
		target.Kind = routerproto.TargetHTTP
		target.Host = routerproto.CanonicalGenerationHost(project.Name, dep.Number)
		target.Port = uint16(web.Port)
	case cobaltfile.TypeStatic, cobaltfile.TypeGenerator:
		target.Kind = routerproto.TargetStatic
		target.StaticKey = routerproto.CanonicalStaticKey(project.ID, dep.ID)
	default:
		return routerproto.TargetV1{}, fmt.Errorf("deploy: unsupported public web type %q", web.Type)
	}
	return target, nil
}
