package ussd_test

import (
	"reflect"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/api"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
)

var appCaller = reflect.TypeFor[adapters.AppCaller]()

// holdsCaller reports where t can hold an AppCaller: a field of that
// type, a type implementing it, or one inside a struct, pointer, slice,
// array or map; an interface's methods' parameters and results too.
func holdsCaller(t reflect.Type, seen map[reflect.Type]bool) (string, bool) {
	if seen[t] {
		return "", false
	}
	seen[t] = true
	if t == appCaller || (t.Kind() != reflect.Interface && t.Implements(appCaller)) ||
		(t.Kind() != reflect.Interface && reflect.PointerTo(t).Implements(appCaller)) {
		return t.String(), true
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Chan:
		return holdsCaller(t.Elem(), seen)
	case reflect.Map:
		if p, ok := holdsCaller(t.Key(), seen); ok {
			return p, true
		}
		return holdsCaller(t.Elem(), seen)
	case reflect.Struct:
		for i := range t.NumField() {
			if p, ok := holdsCaller(t.Field(i).Type, seen); ok {
				return t.String() + "." + t.Field(i).Name + " > " + p, true
			}
		}
	case reflect.Interface:
		for i := range t.NumMethod() {
			m := t.Method(i).Type
			for j := range m.NumIn() {
				if p, ok := holdsCaller(m.In(j), seen); ok {
					return t.String() + "." + t.Method(i).Name + " > " + p, true
				}
			}
			for j := range m.NumOut() {
				if p, ok := holdsCaller(m.Out(j), seen); ok {
					return t.String() + "." + t.Method(i).Name + " > " + p, true
				}
			}
		}
	}
	return "", false
}

// TestClientURLs_NoClientOperationReachesThem is the isolation contract's
// proof for clienturl.go (test/contract/isolation_test.go): of what serves
// the operations open to API clients, only the handset simulator (task
// 11.8) holds an AppCaller: the apps API's handler reaches it only
// through its Simulator, and the apps' use cases not at all. So a
// client's URL is called only by a gateway's step or a simulator
// session, and a simulator session is a sandbox one that calls only a
// sandbox app's URLs (a live menu is previewed with none):
// app/environment_integration_test.go's TestClientURLs_EnvironmentScoped
// proves that, the simulator's entry included.
func TestClientURLs_NoClientOperationReachesThem(t *testing.T) {
	handler := reflect.TypeFor[api.AppsHandler]()
	for i := range handler.NumField() {
		f := handler.Field(i)
		typ := f.Type
		if f.Name == "Simulator" {
			typ = reflect.TypeFor[app.Simulator]() // the concrete type it serves
			if _, ok := holdsCaller(typ, map[reflect.Type]bool{}); !ok {
				t.Fatal("the walk doesn't find the simulator's AppCaller: it proves nothing")
			}
			continue
		}
		if path, ok := holdsCaller(typ, map[reflect.Type]bool{}); ok {
			t.Errorf("AppsHandler.%s can reach a client's URL: %s", f.Name, path)
		}
	}
	for _, typ := range []reflect.Type{reflect.TypeFor[app.Apps](), reflect.TypeFor[api.AppsService](), reflect.TypeFor[api.SimulatorService]()} {
		if path, ok := holdsCaller(typ, map[reflect.Type]bool{}); ok {
			t.Errorf("%s can reach a client's URL: %s", typ, path)
		}
	}
	if _, ok := holdsCaller(reflect.TypeFor[app.Service](), map[reflect.Type]bool{}); !ok {
		t.Fatal("the walk doesn't find the step service's AppCaller: it proves nothing")
	}
}
