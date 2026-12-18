package httphost

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/hollis-labs/substrate/module"
	"github.com/hollis-labs/substrate/servicedoc"
)

// Published URLs can include the deployment's reverse-proxy prefix. When no
// canonical address is configured, use relative-to-this-host discovery.
func serviceDiscovery(app *module.App, cfg map[string]any) ([]Mount, error) {
	public, _ := cfg["public_url"].(string)
	base, _ := cfg["base_url"].(string)
	for _, v := range []string{public, base} {
		if v != "" {
			if _, err := servicedoc.ServiceURL(v); err != nil {
				return nil, err
			}
		}
	}
	_, identity := app.Value("identity.service")
	var pairing *servicedoc.Pairing
	scopes := map[string]servicedoc.Scope{}
	paths := map[string]map[string]any{}
	for _, route := range module.Routes(app) {
		if identity && route.Public && route.Pattern() == "POST /api/pair" {
			pairing = &servicedoc.Pairing{ExpectedScopes: true}
		}
		if route.Scope != "" {
			scopes[route.Scope] = servicedoc.Scope{ID: route.Scope}
		}
		path := route.Path
		var params []map[string]any
		for _, part := range strings.Split(route.Path, "/") {
			if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
				name := strings.TrimSuffix(part[1:len(part)-1], "...")
				if name == "$" {
					path = strings.Replace(path, "{$}", "", 1)
					continue
				}
				path = strings.Replace(path, part, "{"+name+"}", 1)
				params = append(params, map[string]any{"in": "path", "name": name, "required": true, "schema": map[string]string{"type": "string"}})
			}
		}
		if paths[path] == nil {
			paths[path] = map[string]any{}
		}
		op := map[string]any{"responses": map[string]any{"default": map[string]string{"description": "Service response"}}}
		if typed, ok := route.Handler.(interface {
			JSONTypes() (reflect.Type, reflect.Type)
		}); ok {
			request, response := typed.JSONTypes()
			for i, t := range []reflect.Type{request, response} {
				if t == nil {
					continue
				}
				schema, err := jsonschema.ForType(t, nil)
				if err != nil {
					return nil, fmt.Errorf("%s schema: %w", route.Pattern(), err)
				}
				content := map[string]any{"application/json": map[string]any{"schema": schema}}
				if i == 0 {
					op["requestBody"] = map[string]any{"content": content}
				} else {
					op["responses"] = map[string]any{"200": map[string]any{"description": "Success", "content": content}}
				}
			}
		}
		if len(params) > 0 {
			op["parameters"] = params
		}
		if !route.Public {
			op["security"] = []map[string][]string{{"bearer": {}}}
			if route.Scope != "" {
				op["x-scope"] = route.Scope
			}
		}
		method := strings.ToLower(route.Method)
		if method == "*" {
			method = "x-any-method"
		}
		paths[path][method] = op
	}
	if metadata, ok := cfg["scope_info"].(map[string]any); ok {
		for id, raw := range metadata {
			scope, ok := scopes[id]
			if !ok {
				return nil, fmt.Errorf("httphost.scope_info: scope %q has no registered route", id)
			}
			data, ok := raw.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("httphost.scope_info: expected metadata for %q", id)
			}
			scope.Description, _ = data["description"].(string)
			scope.Default, _ = data["default"].(bool)
			scopes[id] = scope
		}
	}
	ordered := make([]servicedoc.Scope, 0, len(scopes))
	for _, s := range scopes {
		if strings.TrimSpace(s.Description) == "" {
			s.Description = s.ID
		}
		ordered = append(ordered, s)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
	audience, _ := cfg["audience"].(string)
	if audience == "" {
		audience = app.Name
	}
	spec := map[string]any{"openapi": "3.1.0", "info": map[string]string{"title": app.Name, "version": "1"}, "paths": paths, "components": map[string]any{"securitySchemes": map[string]any{"bearer": map[string]string{"type": "http", "scheme": "bearer"}}}}
	specBytes, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	return []Mount{
		{Pattern: "GET " + servicedoc.Path, Open: true, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			address := public
			if address == "" {
				scheme := "https"
				if r.TLS == nil {
					scheme = "http"
				}
				u := url.URL{Scheme: scheme, Host: r.Host}
				address = u.String()
				w.Header().Set("Cache-Control", "no-store")
			}
			apiBase := base
			if apiBase == "" {
				apiBase = address
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(servicedoc.Manifest{Pairing: pairing, Name: app.Name, Audience: audience, BaseURL: apiBase, PublicURL: address, Scopes: ordered, OpenAPI: strings.TrimRight(address, "/") + "/openapi.json"})
		})},
		{Pattern: "GET /openapi.json", Open: true, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(specBytes)
		})},
	}, nil
}
