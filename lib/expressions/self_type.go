package expressions

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/cel-go/cel"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiservercel "k8s.io/apiserver/pkg/cel"
	"k8s.io/apiserver/pkg/cel/environment"
)

const (
	selfVariable = "self"
	// CEL would read a type called self.spec as the field, so the type has another name.
	selfTypeName = "kratix.self"
	// MaybeAssignTypeName only renames object types with this name.
	unnamedObject = "object"
	unknownSize   = -1
	// CEL doesn't export this name.
	optionalTypeName = "optional_type"
	// CEL takes about four times as long to type-check an expression for each of these chained in it, and
	// has no limit of its own: 12 take over 20 seconds.
	maxOptionalMapCalls = 6
)

var optionalMapCalls = regexp.MustCompile(`\bopt(Flat)?Map\b`)

// SelfType is what expressions can read: the spec, status and metadata of the object they are for, as self.
type SelfType struct {
	schema *apiextensionsv1.JSONSchemaProps
	env    *cel.Env
}

// NewSelfType takes the schema of the whole object. Without one, self has no spec.
func NewSelfType(schema *apiextensionsv1.JSONSchemaProps, namespaced bool) (*SelfType, error) {
	if schema == nil {
		schema = &apiextensionsv1.JSONSchemaProps{}
	}
	self := selfDeclaration(schema, namespaced)

	version := environment.DefaultCompatibilityVersion()
	envSet, err := environment.MustBaseEnvSet(version).Extend(environment.VersionedOptions{
		IntroducedVersion: version,
		EnvOptions:        []cel.EnvOption{cel.Variable(selfVariable, self.CelType())},
		DeclTypes:         []*apiservercel.DeclType{self},
	})
	if err != nil {
		return nil, fmt.Errorf("preparing to read CEL expressions: %w", err)
	}
	env := envSet.NewExpressionsEnv()
	if env, err = env.Extend(cel.CustomTypeAdapter(sortedMapAdapter{env.CELTypeAdapter()})); err != nil {
		return nil, fmt.Errorf("preparing to read CEL expressions: %w", err)
	}
	return &SelfType{schema: schema, env: env}, nil
}

// Check type-checks every expression in a manifest, without evaluating any.
func (t *SelfType) Check(manifest map[string]any) error {
	_, err := replaceExpressions(manifest, func(parts []part) (any, error) {
		var errs []error
		for _, p := range parts {
			if p.expression != "" {
				_, err := t.compile(p.expression, len(parts) > 1)
				errs = append(errs, err)
			}
		}
		return nil, errors.Join(errs...)
	})
	return err
}

func (t *SelfType) compile(expression string, partOfText bool) (*cel.Ast, error) {
	if calls := len(optionalMapCalls.FindAllString(expression, -1)); calls > maxOptionalMapCalls {
		return nil, inExpression(expression, fmt.Errorf("uses optMap() and optFlatMap() %d times, more than the limit of %d",
			calls, maxOptionalMapCalls))
	}
	ast, issues := t.env.Compile(expression)
	if issues.Err() != nil {
		var messages []string
		for _, issue := range issues.Errors() {
			messages = append(messages, issue.Message)
		}
		return nil, inExpression(expression, errors.New(strings.Join(messages, "; ")))
	}
	if ast.OutputType().TypeName() == optionalTypeName {
		return nil, inExpression(expression, errors.New("an optional needs a fallback; add .orValue(...)"))
	}
	if err := checkLoopOrder(ast); err != nil {
		return nil, inExpression(expression, err)
	}
	check := checkCanBeValue
	if partOfText {
		check = checkCanBePartOfText
	}
	if err := check(ast.OutputType()); err != nil {
		return nil, inExpression(expression, err)
	}
	return ast, nil
}

func checkCanBeValue(outputType *cel.Type) error {
	switch outputType.Kind() {
	case cel.DynKind, cel.AnyKind, cel.NullTypeKind, cel.BoolKind, cel.IntKind, cel.DoubleKind, cel.StringKind,
		cel.ListKind, cel.MapKind, cel.StructKind:
		return nil
	default:
		return fmt.Errorf("a manifest can't hold a %s; convert it, for example with string()", outputType.TypeName())
	}
}

func checkCanBePartOfText(outputType *cel.Type) error {
	switch outputType.Kind() {
	case cel.ListKind:
		return errors.New("a list can't be part of text")
	case cel.MapKind, cel.StructKind:
		return errors.New("an object can't be part of text")
	case cel.NullTypeKind:
		return errors.New("null can't be part of text")
	default:
		return nil
	}
}

func inExpression(expression string, err error) error {
	return fmt.Errorf(`expression "%s": %w`, expression, err)
}

func selfDeclaration(schema *apiextensionsv1.JSONSchemaProps, namespaced bool) *apiservercel.DeclType {
	textByName := apiservercel.NewMapType(apiservercel.StringType, apiservercel.StringType, unknownSize)
	metadata := map[string]*apiservercel.DeclType{
		"name":        apiservercel.StringType,
		"labels":      textByName,
		"annotations": textByName,
	}
	if namespaced {
		metadata["namespace"] = apiservercel.StringType
	}

	self := map[string]*apiservercel.DeclType{
		"metadata": objectDeclaration(metadata),
		// Pipelines can write status fields the schema doesn't declare.
		"status": apiservercel.DynType,
	}
	if spec, ok := schema.Properties["spec"]; ok {
		self["spec"] = declarationFor(&spec)
	} else if keepsUnknownFields(schema) {
		self["spec"] = apiservercel.DynType
	}
	return objectDeclaration(self).MaybeAssignTypeName(selfTypeName)
}

// declarationFor leaves a field to be checked when it is evaluated if its schema doesn't say what it holds.
func declarationFor(schema *apiextensionsv1.JSONSchemaProps) *apiservercel.DeclType {
	if schema.XIntOrString || keepsUnknownFields(schema) {
		return apiservercel.DynType
	}
	switch schema.Type {
	case "string":
		return apiservercel.StringType
	case "integer":
		return apiservercel.IntType
	case "number":
		return apiservercel.DoubleType
	case "boolean":
		return apiservercel.BoolType
	case "array":
		if schema.Items != nil && schema.Items.Schema != nil {
			return apiservercel.NewListType(declarationFor(schema.Items.Schema), unknownSize)
		}
	case "object":
		if additional := schema.AdditionalProperties; additional != nil && (additional.Allows || additional.Schema != nil) {
			valueType := apiservercel.DynType
			if additional.Schema != nil {
				valueType = declarationFor(additional.Schema)
			}
			return apiservercel.NewMapType(apiservercel.StringType, valueType, unknownSize)
		}
		fields := map[string]*apiservercel.DeclType{}
		for name, field := range schema.Properties {
			fields[name] = declarationFor(&field)
		}
		return objectDeclaration(fields)
	}
	return apiservercel.DynType
}

func keepsUnknownFields(schema *apiextensionsv1.JSONSchemaProps) bool {
	return schema.XPreserveUnknownFields != nil && *schema.XPreserveUnknownFields
}

func objectDeclaration(fieldTypes map[string]*apiservercel.DeclType) *apiservercel.DeclType {
	fields := make(map[string]*apiservercel.DeclField, len(fieldTypes))
	for name, fieldType := range fieldTypes {
		fields[name] = apiservercel.NewDeclField(name, fieldType, false, nil, nil)
	}
	return apiservercel.NewObjectType(unnamedObject, fields)
}
