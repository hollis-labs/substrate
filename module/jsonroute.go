package module

import (
	"net/http"
	"reflect"
)

// JSONRoute attaches wire types to a handler registered through AddRoutes.
// Pass nil for an absent body. Only a successful response is described here.
func JSONRoute(h http.Handler, request, response any) http.Handler {
	return &jsonRoute{Handler: h, request: reflect.TypeOf(request), response: reflect.TypeOf(response)}
}

type jsonRoute struct {
	http.Handler
	request, response reflect.Type
}

func (r *jsonRoute) JSONTypes() (reflect.Type, reflect.Type) { return r.request, r.response }
