package agy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/nexustar/usher/pkg/acp"
	"github.com/nexustar/usher/pkg/backend"
)

// Models is the account's catalog as the last live worker reported it: agy
// lists models only to a session.
type Models struct {
	Path string
}

type modelsDocument struct {
	Models []backend.Model `json:"models"`
}

// catalog crosses the model option with the thinking levels, which agy
// offers for every model alike.
func catalog(opts []acp.ConfigOption) []backend.Model {
	var models []acp.ConfigValue
	var levels []string
	for _, o := range opts {
		switch o.ID {
		case optModel:
			models = o.Options
		case optEffort:
			for _, v := range o.Options {
				levels = append(levels, v.Value)
			}
		}
	}
	out := make([]backend.Model, 0, len(models))
	for _, m := range models {
		if m.Value == "" {
			continue
		}
		name := m.Name
		if name == "" {
			name = m.Value
		}
		out = append(out, backend.Model{ID: m.Value, DisplayName: name, ThinkingLevels: levels})
	}
	return out
}

func (m Models) save(opts []acp.ConfigOption) error {
	models := catalog(opts)
	if m.Path == "" || len(models) == 0 {
		return nil
	}
	data, err := json.MarshalIndent(modelsDocument{Models: models}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.Path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(m.Path), ".agy-models-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), m.Path)
}

func (m Models) Models(context.Context) ([]backend.Model, error) {
	raw, err := os.ReadFile(m.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc modelsDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return doc.Models, nil
}

func (m Models) ValidateModel(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	models, err := m.Models(ctx)
	if err != nil {
		return err
	}
	// Before any worker ran there is nothing to check against.
	if len(models) == 0 {
		return nil
	}
	for _, candidate := range models {
		if candidate.ID == id {
			return nil
		}
	}
	return fmt.Errorf("unknown agy model %q", id)
}

func (Models) DefaultEffort(context.Context, string) (string, error) { return "", nil }
