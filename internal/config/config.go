package config

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"dario.cat/mergo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

type Config struct {
	// add new configs here
	// During initialization, the config will be loaded from one or more YAML files and merged together.
	// If a field's value has a 'Default() error' method, it will be called to set default values.
	// If a field's value has a 'Validate() error' method, it will be called to validate the config.
	// If a field's value has a 'Complete() error' method, it will be called to complete the config.
	// These methods will be called in the order Default -> Validate -> Complete.
	// The config printed during startup, therefore its fields should contain json markers.

	// Scheduler is the configuration for the cluster scheduler.
	Scheduler *SchedulerConfig `json:"scheduler,omitempty"`

	// AccessRequest is the configuration for the access request controller.
	AccessRequest *AccessRequestConfig `json:"accessRequest,omitempty" instantiate:"true"`

	// ManagedControlPlane is the configuration for the MCP controller.
	ManagedControlPlane *ManagedControlPlaneConfig `json:"managedControlPlane,omitempty" instantiate:"true"`

	// HelmDeployer is the configuration for the Helm deployer controller.
	HelmDeployer *HelmDeployerConfig `json:"helmDeployer,omitempty" instantiate:"true"`

	// GarbageCollector is the configuration for the garbage collector controller.
	GarbageCollector *GarbageCollectorConfig `json:"garbageCollector,omitempty" instantiate:"true"`
}

type SchedulerConfigGetter func(ctx context.Context) (*SchedulerConfig, error)
type AccessRequestConfigGetter func(ctx context.Context) (*AccessRequestConfig, error)
type ManagedControlPlaneConfigGetter func(ctx context.Context) (*ManagedControlPlaneConfig, error)
type GarbageCollectorConfigGetter func(ctx context.Context) (*GarbageCollectorConfig, error)

// Dump is used for logging and debugging purposes.
func (c *Config) Dump(out io.Writer) error {
	data, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("error marshalling config: %w", err)
	}
	if _, err := out.Write(data); err != nil {
		return fmt.Errorf("error writing config: %w", err)
	}
	return nil
}

// LoadFromBytes builds the config from multiple raw YAML byte slices.
// It merges the configs together, with later configs overriding earlier ones.
func LoadFromBytes(rawConfigs ...[]byte) (*Config, error) {
	var res *Config
	for i, data := range rawConfigs {
		tmp := &Config{}
		if err := yaml.Unmarshal(data, &tmp); err != nil {
			return nil, fmt.Errorf("error unmarshalling raw config at index %d: %w", i, err)
		}
		if res == nil {
			// shortcut to avoid merging if only one config is specified
			res = tmp
			continue
		}
		if err := mergo.Merge(res, tmp, mergo.WithOverride); err != nil {
			return nil, fmt.Errorf("error merging raw config at index %d: %w", i, err)
		}
	}
	return res, nil
}

// LoadFromFiles builds the config from multiple YAML files.
func LoadFromFiles(paths ...string) (*Config, error) {
	rawConfigs := [][]byte{}
	for i, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("error getting file info for path '%s': %w", p, err)
		}
		if fi.IsDir() {
			if err := filepath.WalkDir(p, func(sp string, d fs.DirEntry, err error) error {
				if err != nil {
					return fmt.Errorf("error for path '%s': %w", sp, err)
				}
				if d.IsDir() {
					// skip nested directories
					return nil
				}
				if !strings.HasSuffix(sp, ".yaml") && !strings.HasSuffix(sp, ".yml") && !strings.HasSuffix(sp, ".json") {
					// skip non-YAML files
					return nil
				}
				data, err := os.ReadFile(sp)
				if err != nil {
					return fmt.Errorf("error reading file '%s': %w", sp, err)
				}
				rawConfigs = append(rawConfigs, data)
				return nil
			}); err != nil {
				return nil, fmt.Errorf("error walking directory '%s' at index %d: %w", p, i, err)
			}
		} else {
			data, err := os.ReadFile(p)
			if err != nil {
				return nil, fmt.Errorf("error reading file '%s' at index %d: %w", p, i, err)
			}
			rawConfigs = append(rawConfigs, data)
		}
	}
	return LoadFromBytes(rawConfigs...)
}

// LoadFromConfigMap reads the configuration from a ConfigMap in a Kubernetes cluster.
func LoadFromConfigMap(ctx context.Context, c client.Client, name, namespace string) (*Config, error) {
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{
		Name:      name,
		Namespace: namespace,
	}, cm); err != nil {
		return nil, fmt.Errorf("failed to fetch ConfigMap %s/%s: %w", namespace, name, err)
	}

	// Collect all config data from the ConfigMap
	rawConfigs := [][]byte{}
	for _, value := range cm.Data {
		rawConfigs = append(rawConfigs, []byte(value))
	}

	if len(rawConfigs) == 0 {
		return nil, fmt.Errorf("ConfigMap %s/%s contains no data", namespace, name)
	}

	return LoadFromBytes(rawConfigs...)
}

func (c *Config) DefaultValidateComplete() error {
	if err := c.Default(); err != nil {
		return err
	}
	if err := c.Validate(); err != nil {
		return err
	}
	if err := c.Complete(); err != nil {
		return err
	}
	return nil
}

type Defaultable interface {
	// Default sets default values for the configuration.
	// It is expected to modify the configuration in place.
	// The fieldPath parameter can be used to create error messages.
	Default(fldPath *field.Path) error
}

type Validatable interface {
	// Validate validates the configuration.
	// It should return an error if the configuration is invalid.
	// It is not supposed to modify the configuration in any way.
	// The fieldPath parameter can be used to create error messages.
	Validate(fldPath *field.Path) error
}

type Completable interface {
	// Complete performs any required transformations on the configuration,
	// e.g. filling a map[string]X field from an []X field with keys.
	// It is expected to modify the configuration in place.
	// The fieldPath parameter can be used to create error messages.
	Complete(fldPath *field.Path) error
}

// Default defaults the config by calling the Default() method on each field that implements the Defaultable interface.
func (c *Config) Default() error {
	return c.perform(defaulting)
}

// Validate validates the config by calling the Validate() method on each field that implements the Validatable interface.
func (c *Config) Validate() error {
	return c.perform(validation)
}

// Complete completes the config by calling the Complete() method on each field that implements the Completable interface.
func (c *Config) Complete() error {
	return c.perform(completion)
}

const (
	defaulting actionType = "defaulting"
	validation actionType = "validation"
	completion actionType = "completion"
)

type actionType string

// perform is a helper function to avoid code duplication in Default, Validate and Complete.
// It performs the action specified by the actionType parameter on each field of the config struct.
// It uses reflection to find the fields and their types, and calls the appropriate method on each field.
func (c *Config) perform(action actionType) error {
	v := reflect.ValueOf(c)
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	var intfType reflect.Type
	var funcName string
	switch action {
	case defaulting:
		intfType = reflect.TypeFor[Defaultable]()
		funcName = "Default"
	case validation:
		intfType = reflect.TypeFor[Validatable]()
		funcName = "Validate"
	case completion:
		intfType = reflect.TypeFor[Completable]()
		funcName = "Complete"
	default:
		return fmt.Errorf("internal error: unknown action '%s'", action)
	}
	var errs error
	for i := range v.NumField() {
		sField := v.Field(i)
		if (sField.Kind() == reflect.Slice || sField.Kind() == reflect.Map || sField.Kind() == reflect.Pointer) && sField.IsNil() {
			// skip fields with nil values, unless they have an 'instantiate:"true"' tag
			structField := v.Type().Field(i)
			if structField.Tag.Get("instantiate") == "true" {
				sField.Set(reflect.New(sField.Type().Elem()))
			} else {
				continue
			}
		}
		if sField.CanInterface() {
			var method reflect.Value
			if sField.Type().Implements(intfType) {
				method = sField.MethodByName(funcName)
			} else if sField.CanAddr() && sField.Addr().Type().Implements(intfType) {
				method = sField.Addr().MethodByName(funcName)
			}
			if method.IsValid() {
				fieldMeta := v.Type().Field(i)
				fieldName := fieldMeta.Name
				jsonFieldName := strings.SplitN(fieldMeta.Tag.Get("json"), ",", 2)[0]
				if jsonFieldName != "" {
					fieldName = jsonFieldName
				}
				var err error
				errVal := (method.Call([]reflect.Value{reflect.ValueOf(field.NewPath(fieldName))})[0])
				if errVal.IsValid() && !errVal.IsNil() {
					err = errVal.Interface().(error)
				}
				if err != nil {
					errs = errors.Join(errs, fmt.Errorf("%s failed for %s: %w", string(action), v.Type().Field(i).Name, err))
				}
			}
		}
	}
	return errs
}

// PerformDefaultingValidationCompletion performs defaulting, validation, and completion on the given configuration object,
// as far as the type supports these operations.
func PerformDefaultingValidationCompletion(cfg any, fldPath *field.Path) error {
	if tmp, ok := cfg.(Defaultable); ok {
		if err := tmp.Default(fldPath); err != nil {
			return err
		}
	}
	if tmp, ok := cfg.(Validatable); ok {
		if err := tmp.Validate(fldPath); err != nil {
			return err
		}
	}
	if tmp, ok := cfg.(Completable); ok {
		if err := tmp.Complete(fldPath); err != nil {
			return err
		}
	}
	return nil
}
