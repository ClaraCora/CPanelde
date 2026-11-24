package xray

import (
	"context"
	"reflect"
	"strings"
	"sync/atomic"

	"github.com/ClaraCora/CPanelde/internal/kernel"
	"github.com/ClaraCora/CPanelde/internal/model"
	xrayRouter "github.com/xtls/xray-core/app/router"
	xrayCore "github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/routing"
)

// This attribute is populated at routing time from the authenticated Xray email.
// It is never taken from sniffed HTTP metadata.
const routeScopeAttribute = ":corade-route-scope"

type scopedRouter struct {
	*xrayRouter.Router
	scopes  kernel.RouteScopes
	enabled atomic.Bool
}

type scopedContext struct {
	routing.Context
	attributes map[string]string
}

func (c *scopedContext) GetAttributes() map[string]string { return c.attributes }

func init() {
	configType := reflect.TypeOf((*xrayRouter.Config)(nil))
	createRouter := typeCreatorRegistry[configType]
	typeCreatorRegistry[configType] = func(ctx context.Context, config any) (any, error) {
		feature, err := createRouter(ctx, config)
		if err != nil {
			return nil, err
		}
		return &scopedRouter{Router: feature.(*xrayRouter.Router)}, nil
	}
}

func (r *scopedRouter) PickRoute(ctx routing.Context) (routing.Route, error) {
	if r.enabled.Load() {
		original := ctx.GetAttributes()
		attrs := make(map[string]string, len(original)+1)
		for key, value := range original {
			if !strings.EqualFold(key, routeScopeAttribute) {
				attrs[key] = value
			}
		}
		attrs[routeScopeAttribute] = r.scopes.Lookup(ctx.GetUser())
		ctx = &scopedContext{Context: ctx, attributes: attrs}
	}
	return r.Router.PickRoute(ctx)
}

func updateRouteScopes(instance *xrayCore.Instance, node *model.NodeSpec, users []model.UserSpec) {
	if instance == nil || node == nil || len(node.RouteProfiles) == 0 {
		return
	}
	router, ok := instance.GetFeature(routing.RouterType()).(*scopedRouter)
	if !ok {
		return
	}
	router.scopes.Replace(users, func(user model.UserSpec) string { return userEmail(user.ID) })
	router.enabled.Store(true)
}
