package auth

import (
	"fmt"
	"net/http"

	"github.com/casbin/casbin/v2"
	"github.com/casbin/casbin/v2/model"
	stringadapter "github.com/casbin/casbin/v2/persist/string-adapter"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/httpx"
)

// The effect is allow-and-deny (not plain allow) so a broad grant can be carved
// out by a narrower deny: viewer holds a blanket GET on /api/*, and the only way
// to keep the token/user administration endpoints admin-only is to deny them
// explicitly. A deny always beats an allow, whatever the rule order.
const casbinModel = `
[request_definition]
r = sub, obj, act

[policy_definition]
p = sub, obj, act, eft

[role_definition]
g = _, _

[policy_effect]
e = some(where (p.eft == allow)) && !some(where (p.eft == deny))

[matchers]
m = g(r.sub, p.sub) && keyMatch2(r.obj, p.obj) && r.act == p.act
`

const casbinPolicy = `
p, admin, /api/*, GET, allow
p, admin, /api/*, POST, allow
p, admin, /api/*, PUT, allow
p, admin, /api/*, DELETE, allow
p, viewer, /api/*, GET, allow
p, viewer, /api/auth/tokens, POST, allow
p, viewer, /api/auth/tokens/*, DELETE, allow
p, viewer, /api/auth/admin/*, GET, deny
p, viewer, /api/auth/admin/*, DELETE, deny
p, viewer, /api/logs/check, GET, deny
`

func NewCasbinEnforcer() (*casbin.Enforcer, error) {
	m, err := model.NewModelFromString(casbinModel)
	if err != nil {
		return nil, fmt.Errorf("casbin model: %w", err)
	}

	sa := stringadapter.NewAdapter(casbinPolicy)

	e, err := casbin.NewEnforcer(m, sa)
	if err != nil {
		return nil, fmt.Errorf("casbin enforcer: %w", err)
	}

	return e, nil
}

func NewCasbinMiddleware(cfg config.AuthConfig, enforcer *casbin.Enforcer, logger *zap.Logger) httpx.Middleware {
	if cfg.Mode == config.AuthModeNone || cfg.Mode == "" || enforcer == nil {
		return noopMiddleware()
	}

	return func(next httpx.HandlerFunc) httpx.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) error {
			user := GetUser(r)
			if user == nil {
				countRejection(reasonUnauthenticated)

				return errUnauthorized
			}

			path := r.URL.Path
			method := r.Method
			// ServeMux answers HEAD with the GET route; the policy names only GET.
			if method == http.MethodHead {
				method = http.MethodGet
			}

			allowed, err := enforcer.Enforce(user.Role, path, method)
			if err != nil {
				logger.Error("casbin enforce error", zap.Error(err))
				return errAuthorizationErr
			}

			if !allowed {
				logger.Debug("access denied by RBAC",
					zap.String("user", user.Name),
					zap.String("role", user.Role),
					zap.String("path", path),
					zap.String("method", method),
				)

				countRejection(reasonCasbin)

				return errForbidden
			}

			return next(w, r)
		}
	}
}
