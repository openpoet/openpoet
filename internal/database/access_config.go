package database

import (
	"encoding/json"
	"errors"
	"os"
)

var ErrUnsafeConfig = errors.New("cannot verify removal of protected project configuration")

func (s ManagedSources) CheckConfig(raw []byte, readErr error) error {
	if len(s) == 0 || os.IsNotExist(readErr) {
		return nil
	}
	if readErr != nil {
		return ErrUnsafeConfig
	}
	var cfg struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return ErrUnsafeConfig
	}
	for name := range cfg.Servers {
		if s.Contains(name) {
			return ErrUnsafeConfig
		}
	}
	return nil
}
