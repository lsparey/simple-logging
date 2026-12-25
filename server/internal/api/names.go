package api

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/util/validation"
)

// nameRules maps the request fields that become part of a storage path to the
// rule Kubernetes applies to that kind of name. Those rules leave no room for
// path separators or "..", nor for the store's own dot-directories.
var nameRules = map[string]func(string) []string{
	"namespace": validation.IsDNS1123Label,
	"pod":       validation.IsDNS1123Subdomain,
	"container": validation.IsDNS1123Label,
}

// checkName returns an error if value isn't a valid name for field. An empty
// value passes: whether a field is required is up to each handler.
func checkName(field, value string) error {
	if value == "" {
		return nil
	}
	if problems := nameRules[field](value); len(problems) > 0 {
		return fmt.Errorf("invalid %s: %s", field, strings.Join(problems, "; "))
	}
	return nil
}

// checkRequestNames applies nameRules to msg's fields.
func checkRequestNames(msg any) error {
	m, ok := msg.(proto.Message)
	if !ok {
		return nil
	}
	reflected := m.ProtoReflect()
	fields := reflected.Descriptor().Fields()
	for i := range fields.Len() {
		field := fields.Get(i)
		name := string(field.Name())
		if _, ok := nameRules[name]; !ok {
			continue
		}
		if err := checkName(name, reflected.Get(field).String()); err != nil {
			return connect.NewError(connect.CodeInvalidArgument, err)
		}
	}
	return nil
}

// nameValidator rejects requests naming a namespace, pod or container that
// can't exist. It is an interceptor so that every RPC is covered, including
// ones added later.
type nameValidator struct{}

func (nameValidator) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if err := checkRequestNames(req.Any()); err != nil {
			return nil, err
		}
		return next(ctx, req)
	}
}

func (nameValidator) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (nameValidator) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		return next(ctx, nameValidatingConn{conn})
	}
}

type nameValidatingConn struct{ connect.StreamingHandlerConn }

func (c nameValidatingConn) Receive(msg any) error {
	if err := c.StreamingHandlerConn.Receive(msg); err != nil {
		return err
	}
	return checkRequestNames(msg)
}
