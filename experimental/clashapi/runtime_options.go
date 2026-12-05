package clashapi

import (
	"io"
	"net/http"
	"sort"
	"sync"

	"github.com/sagernet/sing-box/adapter"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/json"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/render"
)

// runtimeOptionsAccess serialises runtime option updates, so that each one is
// validated against the options it will replace.
var runtimeOptionsAccess sync.Mutex

// runtimeOutboundRouter reads and changes the options of running outbounds
// that support it (adapter.OutboundWithRuntimeOptions). Changes apply only to
// the running core and are not written back to the configuration.
//
//	GET   /runtime/outbounds        every such outbound with its options
//	PATCH /runtime/outbounds        update several outbounds, all or none
//	GET   /runtime/outbounds/{name} one outbound with its options
//	PATCH /runtime/outbounds/{name} update one outbound
func runtimeOutboundRouter(server *Server) http.Handler {
	r := chi.NewRouter()
	r.Get("/", getRuntimeOutbounds(server))
	r.Patch("/", patchRuntimeOutbounds(server))
	r.Route("/{name}", func(r chi.Router) {
		r.Use(parseProxyName, findProxyByName(server))
		r.Get("/", getRuntimeOutbound)
		r.Patch("/", patchRuntimeOutbound)
	})
	return r
}

type runtimeOutboundInfo struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	Options any    `json:"options"`
}

func newRuntimeOutboundInfo(outbound adapter.OutboundWithRuntimeOptions) runtimeOutboundInfo {
	return runtimeOutboundInfo{
		Type:    outbound.Type(),
		Name:    outbound.Tag(),
		Options: outbound.RuntimeOptions(),
	}
}

func getRuntimeOutbounds(server *Server) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		runtimeOptionsAccess.Lock()
		defer runtimeOptionsAccess.Unlock()
		outbounds := make([]runtimeOutboundInfo, 0)
		for _, outbound := range server.outbound.Outbounds() {
			if configurable, ok := outbound.(adapter.OutboundWithRuntimeOptions); ok && outbound.Tag() != "" {
				outbounds = append(outbounds, newRuntimeOutboundInfo(configurable))
			}
		}
		sort.Slice(outbounds, func(i, j int) bool {
			return outbounds[i].Name < outbounds[j].Name
		})
		render.JSON(w, r, render.M{"outbounds": outbounds})
	}
}

func runtimeOutboundFromContext(w http.ResponseWriter, r *http.Request) (adapter.OutboundWithRuntimeOptions, bool) {
	outbound := r.Context().Value(CtxKeyProxy).(adapter.Outbound)
	configurable, ok := outbound.(adapter.OutboundWithRuntimeOptions)
	if !ok {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, newError("outbound "+outbound.Tag()+" ("+outbound.Type()+") has no runtime options"))
		return nil, false
	}
	return configurable, true
}

func getRuntimeOutbound(w http.ResponseWriter, r *http.Request) {
	outbound, ok := runtimeOutboundFromContext(w, r)
	if !ok {
		return
	}
	runtimeOptionsAccess.Lock()
	defer runtimeOptionsAccess.Unlock()
	render.JSON(w, r, newRuntimeOutboundInfo(outbound))
}

func patchRuntimeOutbound(w http.ResponseWriter, r *http.Request) {
	outbound, ok := runtimeOutboundFromContext(w, r)
	if !ok {
		return
	}
	var patch map[string]json.RawMessage
	if err := decodeJSONObject(r, &patch); err != nil || patch == nil {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, newError("request body must be a JSON object"))
		return
	}
	runtimeOptionsAccess.Lock()
	defer runtimeOptionsAccess.Unlock()
	apply, err := outbound.PrepareRuntimeOptions(patch)
	if err != nil {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, newError(err.Error()))
		return
	}
	err = apply()
	if err != nil {
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, newError(err.Error()))
		return
	}
	render.JSON(w, r, newRuntimeOutboundInfo(outbound))
}

type runtimeBatchError struct {
	Message string            `json:"message"`
	Errors  map[string]string `json:"errors"`
}

// patchRuntimeOutbounds takes {"<name>": {<options>}, ...}. Every update is
// validated first; when any fails, none is applied and the response lists the
// errors by outbound name.
func patchRuntimeOutbounds(server *Server) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var patches map[string]map[string]json.RawMessage
		if err := decodeJSONObject(r, &patches); err != nil || patches == nil {
			render.Status(r, http.StatusBadRequest)
			render.JSON(w, r, newError("request body must be a JSON object of outbound names to option objects"))
			return
		}
		runtimeOptionsAccess.Lock()
		defer runtimeOptionsAccess.Unlock()
		errors := make(map[string]string)
		outbounds := make(map[string]adapter.OutboundWithRuntimeOptions, len(patches))
		applies := make(map[string]func() error, len(patches))
		names := make([]string, 0, len(patches))
		for name := range patches {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			patch := patches[name]
			outbound, loaded := server.outbound.Outbound(name)
			if !loaded {
				errors[name] = "outbound not found"
				continue
			}
			configurable, ok := outbound.(adapter.OutboundWithRuntimeOptions)
			if !ok {
				errors[name] = "outbound " + outbound.Type() + " has no runtime options"
				continue
			}
			if patch == nil {
				errors[name] = "options must be a JSON object"
				continue
			}
			apply, err := configurable.PrepareRuntimeOptions(patch)
			if err != nil {
				errors[name] = err.Error()
				continue
			}
			outbounds[name] = configurable
			applies[name] = apply
		}
		if len(errors) > 0 {
			render.Status(r, http.StatusBadRequest)
			render.JSON(w, r, runtimeBatchError{Message: "no outbound was updated", Errors: errors})
			return
		}
		// Validation passed, so applying fails only for an outbound that
		// closed meanwhile; the others are still applied.
		for _, name := range names {
			if err := applies[name](); err != nil {
				errors[name] = err.Error()
			}
		}
		if len(errors) > 0 {
			render.Status(r, http.StatusInternalServerError)
			render.JSON(w, r, runtimeBatchError{Message: "some outbounds failed to apply", Errors: errors})
			return
		}
		result := make(map[string]runtimeOutboundInfo, len(outbounds))
		for name, outbound := range outbounds {
			result[name] = newRuntimeOutboundInfo(outbound)
		}
		render.JSON(w, r, render.M{"outbounds": result})
	}
}

// decodeJSONObject decodes the request body, which must hold one JSON value
// and nothing after it.
func decodeJSONObject(r *http.Request, v any) error {
	decoder := json.NewDecoder(r.Body)
	err := decoder.Decode(v)
	if err != nil {
		return err
	}
	if decoder.More() {
		return E.New("unexpected data after the JSON object")
	}
	_, err = decoder.Token()
	if err != io.EOF {
		return E.New("unexpected data after the JSON object")
	}
	return nil
}
