// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"gopkg.in/yaml.v3"
	k8syaml "sigs.k8s.io/yaml"

	protoServicesConfig "github.com/tacplus-dev/operator/tacplus/types/generated/services_config"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
	protoOperatorV1 "github.com/tacplus-dev/operator/tacplus/types/services/operatorv1"
)

const uniConfigOmittedPrefix = "# omitted: "

// publicUniConfig renders fresh YAML so comments cannot carry secrets into a record.
func publicUniConfig(uc *protoOperatorV1.UniConfig) (*protoOperatorV1.UniConfig, error) {
	op, err := UniConfigOperator(uc)
	if err != nil {
		return nil, err
	}
	operator, err := protoOperator.ConfigToYAML(op)
	if err != nil {
		return nil, fmt.Errorf("uni-config: operator: cannot serialize Config")
	}
	public := &protoOperatorV1.UniConfig{
		Operator:        string(operator),
		Services:        make(map[string]string, len(uc.Services)),
		OpaPolicies:     maps.Clone(uc.OpaPolicies),
		SecretVersions:  maps.Clone(uc.SecretVersions),
		PublicRootCerts: uc.PublicRootCerts,
		TraceId:         uc.TraceId,
		Noop:            uc.Noop,
	}
	for _, name := range sortedKeys(uc.GetServices()) {
		service, err := publicServiceConfig(name, uc.Services[name])
		if err != nil {
			return nil, err
		}
		public.Services[name] = service
	}
	return public, nil
}

func serviceConfigField(name string) protoreflect.FieldDescriptor {
	holder := (*protoServicesConfig.Services)(nil).ProtoReflect().Descriptor()
	return holder.Fields().ByName(protoreflect.Name(name + "_config"))
}

// parseServiceConfig decodes YAML into the generated holder's concrete field type.
func parseServiceConfig(fd protoreflect.FieldDescriptor, raw string) (*protoServicesConfig.Services, error) {
	name := strings.TrimSuffix(string(fd.Name()), "_config")
	invalid := fmt.Errorf("uni-config: services.%s: a value does not have its field's type in %s's Config", name, name)
	var tree any
	if err := yaml.Unmarshal([]byte(raw), &tree); err != nil {
		return nil, invalid
	}
	data, err := json.Marshal(tree)
	if err != nil {
		return nil, invalid
	}
	holder := &protoServicesConfig.Services{}
	config := holder.ProtoReflect().Mutable(fd).Message()
	if err := protojson.Unmarshal(data, config.Interface()); err != nil {
		return nil, invalid
	}
	return holder, nil
}

func publicServiceConfig(name, raw string) (string, error) {
	if isOmittedServiceConfig(name, raw) {
		return raw, nil
	}
	fd := serviceConfigField(name)
	if fd == nil {
		return omittedServiceConfig(name, raw), nil
	}
	holder, err := parseServiceConfig(fd, raw)
	if err != nil {
		return "", err
	}
	config := holder.ProtoReflect().Get(fd)
	if hasServiceRedactor(fd) {
		config = protoServicesConfig.RedactServices(holder).ProtoReflect().Get(fd)
	} else if hasStringOrBytes(config) {
		return omittedServiceConfig(name, raw), nil
	}
	data, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(config.Message().Interface())
	if err == nil {
		data, err = k8syaml.JSONToYAML(data)
	}
	if err != nil {
		return "", fmt.Errorf("uni-config: services.%s: cannot serialize Config", name)
	}
	return string(data), nil
}

const omittedServiceFormat = uniConfigOmittedPrefix + "no generated redactor covers services.%s, so its YAML is not shown (fail closed); "

func omittedServiceConfig(name, raw string) string {
	return fmt.Sprintf(omittedServiceFormat+"sha256:%x\n", name, sha256.Sum256([]byte(raw)))
}

// isOmittedServiceConfig recognizes only a complete notice for this service.
func isOmittedServiceConfig(name, value string) bool {
	if !strings.HasPrefix(value, uniConfigOmittedPrefix) {
		return false
	}
	prefix := regexp.QuoteMeta(fmt.Sprintf(omittedServiceFormat, name))
	match, err := regexp.MatchString("^"+prefix+`sha256:[0-9a-f]{64}\n$`, value)
	return err == nil && match
}

// hasServiceRedactor asks the generated redactor whether it changes this service.
func hasServiceRedactor(fd protoreflect.FieldDescriptor) bool {
	holder := &protoServicesConfig.Services{}
	probe := holder.ProtoReflect().Mutable(fd).Message()
	fillRedactionProbe(probe, 0)
	redacted := protoServicesConfig.RedactServices(holder).ProtoReflect().Get(fd).Message()
	return !proto.Equal(probe.Interface(), redacted.Interface())
}

// fillRedactionProbe sets string and bytes leaves, bounding recursive message types.
func fillRedactionProbe(m protoreflect.Message, depth int) {
	if depth >= 8 {
		return
	}
	fields := m.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		switch {
		case fd.IsMap():
			entries := m.Mutable(fd).Map()
			key := redactionProbeValue(fd.MapKey().Default(), depth).MapKey()
			entries.Set(key, redactionProbeValue(entries.NewValue(), depth))
		case fd.IsList():
			list := m.Mutable(fd).List()
			list.Append(redactionProbeValue(list.NewElement(), depth))
		default:
			m.Set(fd, redactionProbeValue(m.NewField(fd), depth))
		}
	}
}

func redactionProbeValue(v protoreflect.Value, depth int) protoreflect.Value {
	switch value := v.Interface().(type) {
	case string:
		return protoreflect.ValueOfString("probe")
	case []byte:
		return protoreflect.ValueOfBytes([]byte("probe"))
	case protoreflect.Message:
		fillRedactionProbe(value, depth+1)
	}
	return v
}

// hasStringOrBytes visits populated fields, including map keys and collection elements.
func hasStringOrBytes(v protoreflect.Value) bool {
	var found bool
	switch value := v.Interface().(type) {
	case string, []byte:
		return true
	case protoreflect.Message:
		value.Range(func(_ protoreflect.FieldDescriptor, field protoreflect.Value) bool {
			found = hasStringOrBytes(field)
			return !found
		})
	case protoreflect.Map:
		value.Range(func(key protoreflect.MapKey, entry protoreflect.Value) bool {
			found = hasStringOrBytes(key.Value()) || hasStringOrBytes(entry)
			return !found
		})
	case protoreflect.List:
		for i := 0; i < value.Len(); i++ {
			if hasStringOrBytes(value.Get(i)) {
				return true
			}
		}
	}
	return found
}
