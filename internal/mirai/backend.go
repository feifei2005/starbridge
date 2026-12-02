package mirai

import (
	"context"
	"encoding/json"
	"fmt"
)

type CommandError struct {
	Code    int
	Message string
}

func (e *CommandError) Error() string {
	return fmt.Sprintf("mirai command error %d: %s", e.Code, e.Message)
}

type Backend interface {
	Execute(context.Context, string, json.RawMessage) (any, *CommandError)
}

type ImageBackend interface {
	StageImage(kind, filename string, data []byte) (any, *CommandError)
}

type HealthBackend interface {
	Health() map[string]any
}

type MappingBackend interface {
	Mappings() any
}
