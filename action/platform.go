package action

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
)

//go:embed registry.json
var platformRegistryJSON []byte

// Platform type categories from genius/types/v1/registry.json.
const (
	platformCategoryPrimitive     = "primitive"
	platformCategoryResourceValue = "resource_value"
	platformCategoryResourceRef   = "resource_ref"
)

type platformType struct {
	ID             string         `json:"id"`
	Category       string         `json:"category"`
	DisplayName    string         `json:"display_name"`
	Description    string         `json:"description"`
	JSONSchemaType string         `json:"json_schema_type,omitempty"`
	Resource       string         `json:"resource,omitempty"`
	ValueTypeID    string         `json:"value_type_id,omitempty"`
	RefTypeID      string         `json:"ref_type_id,omitempty"`
	ShallowSchema  map[string]any `json:"shallow_schema,omitempty"`
}

type platformRegistryFile struct {
	Types []platformType `json:"types"`
}

var (
	platformOnce sync.Once
	platformByID map[string]*platformType
	platformErr  error
)

func loadPlatformRegistry() error {
	platformOnce.Do(func() {
		var file platformRegistryFile
		if err := json.Unmarshal(platformRegistryJSON, &file); err != nil {
			platformErr = fmt.Errorf("platform registry: %w", err)
			return
		}
		platformByID = make(map[string]*platformType, len(file.Types))
		for i := range file.Types {
			t := file.Types[i]
			id := strings.TrimSpace(t.ID)
			if id == "" {
				platformErr = fmt.Errorf("platform registry: type %d missing id", i)
				return
			}
			t.ID = id
			platformByID[id] = &t
		}
	})
	return platformErr
}

func lookupPlatformType(id string) (*platformType, error) {
	if err := loadPlatformRegistry(); err != nil {
		return nil, err
	}
	id = strings.TrimSpace(id)
	t := platformByID[id]
	if t == nil {
		return nil, fmt.Errorf("unknown platform type %q", id)
	}
	return t, nil
}

// PlatformTypeIDs returns every builtin platform type id (primitives + resource pairs).
func PlatformTypeIDs() ([]string, error) {
	if err := loadPlatformRegistry(); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(platformByID))
	for id := range platformByID {
		out = append(out, id)
	}
	return out, nil
}

func (t *platformType) propertySchema() (*jsonschema.Schema, error) {
	if t == nil {
		return &jsonschema.Schema{Type: "string"}, nil
	}
	switch t.Category {
	case platformCategoryResourceRef:
		js := strings.TrimSpace(t.JSONSchemaType)
		if js == "" {
			js = "string"
		}
		return &jsonschema.Schema{
			Type:        js,
			Description: t.Description,
			Extra:       map[string]any{"x-platform-type": t.ID},
		}, nil
	case platformCategoryResourceValue:
		if len(t.ShallowSchema) == 0 {
			return &jsonschema.Schema{
				Type:                 "object",
				AdditionalProperties: &jsonschema.Schema{},
				Extra:                map[string]any{"x-platform-type": t.ID},
			}, nil
		}
		raw, err := json.Marshal(t.ShallowSchema)
		if err != nil {
			return nil, err
		}
		var sch jsonschema.Schema
		if err := json.Unmarshal(raw, &sch); err != nil {
			return nil, fmt.Errorf("platform type %s shallow schema: %w", t.ID, err)
		}
		if sch.Extra == nil {
			sch.Extra = map[string]any{}
		}
		sch.Extra["x-platform-type"] = t.ID
		if sch.Description == "" {
			sch.Description = t.Description
		}
		return &sch, nil
	default:
		js := strings.TrimSpace(t.JSONSchemaType)
		if js == "" {
			js = t.ID
		}
		return &jsonschema.Schema{
			Type:        js,
			Description: t.Description,
			Extra:       map[string]any{"x-platform-type": t.ID},
		}, nil
	}
}

// applyPlatformTag replaces the property schema with the platform type's wire
// schema and sets x-platform-type. Returns true when a platform tag was applied.
func applyPlatformTag(fieldName, tag string, prop **jsonschema.Schema) (bool, error) {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return false, nil
	}
	pt, err := lookupPlatformType(tag)
	if err != nil {
		return false, fmt.Errorf("field %s platform: %w", fieldName, err)
	}
	sch, err := pt.propertySchema()
	if err != nil {
		return false, fmt.Errorf("field %s platform: %w", fieldName, err)
	}
	// Keep an existing description from jsonschema inference when the registry
	// description is empty or the author already set one via jsonschema tag.
	if *prop != nil && strings.TrimSpace((*prop).Description) != "" {
		sch.Description = (*prop).Description
	}
	*prop = sch
	return true, nil
}
