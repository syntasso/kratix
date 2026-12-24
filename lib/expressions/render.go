package expressions

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/common/types/traits"
	"github.com/google/cel-go/interpreter"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/cel/library"
)

const (
	costLimitPerExpression = celconfig.PerCallLimit
	costLimitPerStep       = celconfig.RuntimeCELCostBudget

	// CEL shares repeated values, so a cheap result can be huge once it is written out.
	sizeLimitPerStep = 10 << 20
	sizePerValue     = 16
)

var errTooLarge = fmt.Errorf("the step's expressions give more than the limit of %d MiB together", sizeLimitPerStep>>20)

// WaitingError says an expression reads a status field that isn't set yet.
type WaitingError struct {
	Field string
}

func (e WaitingError) Error() string {
	return "waiting for " + e.Field
}

// Renderer fills the manifests of one step. All of them share the same limits.
type Renderer struct {
	selfType *SelfType
	self     map[string]any
	cost     uint64
	size     int
}

// NewRenderer takes the object expressions read as self, which it never changes.
func (t *SelfType) NewRenderer(self map[string]any) *Renderer {
	return &Renderer{selfType: t, self: t.readableFields(self)}
}

// Render returns a copy of a manifest with its expressions replaced by their results. It returns a
// WaitingError only when nothing worse is wrong.
func (r *Renderer) Render(manifest map[string]any) (map[string]any, error) {
	var firstWaiting error
	rendered, err := replaceExpressions(manifest, func(parts []part) (any, error) {
		value, err := r.valueOf(parts)
		if errors.As(err, &WaitingError{}) {
			if firstWaiting == nil {
				firstWaiting = err
			}
			return nil, nil
		}
		return value, err
	})
	if r.cost > costLimitPerStep {
		return nil, fmt.Errorf("the step's expressions cost more than the limit of %d together", uint64(costLimitPerStep))
	}
	if r.size > sizeLimitPerStep {
		return nil, errTooLarge
	}
	if err != nil {
		return nil, err
	}
	if firstWaiting != nil {
		return nil, firstWaiting
	}
	return rendered, nil
}

func (r *Renderer) valueOf(parts []part) (any, error) {
	if len(parts) == 1 && parts[0].expression != "" {
		result, err := r.evaluate(parts[0].expression, false)
		if err != nil {
			return nil, err
		}
		value, err := r.toJSONValue(result)
		if err != nil {
			return nil, inExpression(parts[0].expression, err)
		}
		return value, nil
	}

	var text strings.Builder
	var waiting error
	for _, p := range parts {
		if p.expression == "" {
			text.WriteString(p.literal)
			continue
		}
		result, err := r.evaluate(p.expression, true)
		if errors.As(err, &WaitingError{}) {
			if waiting == nil {
				waiting = err
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		resultText, err := r.toText(result)
		if err != nil {
			return nil, inExpression(p.expression, err)
		}
		text.WriteString(resultText)
	}
	if waiting != nil {
		return nil, waiting
	}
	return text.String(), nil
}

func (r *Renderer) evaluate(expression string, partOfText bool) (ref.Val, error) {
	if r.cost > costLimitPerStep || r.size > sizeLimitPerStep {
		return types.NullValue, nil // Render reports it
	}
	compiled, err := r.selfType.compile(expression, partOfText)
	if err != nil {
		return nil, err
	}
	program, err := r.selfType.env.Program(compiled, cel.CustomDecoratorV2(sortMapLiterals),
		cel.CostLimit(costLimitPerExpression), cel.CostTracking(&library.CostEstimator{}))
	if err != nil {
		return nil, inExpression(expression, err)
	}

	result, details, err := program.Eval(map[string]any{selfVariable: r.self})
	if details != nil && details.ActualCost() != nil {
		cost := *details.ActualCost()
		r.cost += cost
		if cost > costLimitPerExpression {
			return nil, inExpression(expression, fmt.Errorf("costs more than the limit of %d", costLimitPerExpression))
		}
	}
	if err != nil {
		if path := r.failedPath(compiled, err); len(path) > 0 && path[0] == "status" && !isSet(r.self, path) {
			return nil, WaitingError{Field: path.String()}
		}
		return nil, inExpression(expression, err)
	}
	return result, nil
}

// fieldPath is a field of self. A part is the name of a field, a position in a list, or unknownKey.
type fieldPath []any

// unknownKey is a key the expression works out, such as the last part of self.status.hosts[self.spec.region].
type unknownKey struct{}

// String stops at an unknown key.
func (p fieldPath) String() string {
	text := selfVariable
	for _, part := range p {
		switch typed := part.(type) {
		case string:
			text += "." + typed
		case int64:
			text += fmt.Sprintf("[%d]", typed)
		default:
			return text
		}
	}
	return text
}

// failedPath is the field of self that evaluation failed to read, such as [status host], or nil if it failed on
// something else.
func (r *Renderer) failedPath(compiled *cel.Ast, evaluationErr error) fieldPath {
	var celErr *types.Err
	if !errors.As(evaluationErr, &celErr) || !strings.Contains(celErr.Error(), "no such key") {
		return nil
	}
	// Tracking state in the first evaluation would stop CEL from counting its whole cost.
	program, err := r.selfType.env.Program(compiled, cel.CustomDecoratorV2(sortMapLiterals), cel.EvalOptions(cel.OptTrackState))
	if err != nil {
		return nil
	}
	_, details, _ := program.Eval(map[string]any{selfVariable: r.self})
	if details == nil {
		return nil
	}

	var path fieldPath
	ast.PostOrderVisit(compiled.NativeRep().Expr(), ast.NewExprVisitor(func(expr ast.Expr) {
		if expr.ID() == celErr.NodeID() {
			path, _ = pathFromSelf(expr, details.State())
		}
	}))
	return path
}

// pathFromSelf reads self.status.host and self.status['host'] as [status host]. For a ? b : c, it reads the
// branch that ran.
func pathFromSelf(expr ast.Expr, state interpreter.EvalState) (path fieldPath, readsSelf bool) {
	switch expr.Kind() {
	case ast.IdentKind:
		return nil, expr.AsIdent() == selfVariable
	case ast.SelectKind:
		path, readsSelf = pathFromSelf(expr.AsSelect().Operand(), state)
		if !readsSelf || expr.AsSelect().IsTestOnly() {
			return path, readsSelf // has() only fails on what holds the field
		}
		return append(path, expr.AsSelect().FieldName()), true
	case ast.CallKind:
		args := expr.AsCall().Args()
		switch expr.AsCall().FunctionName() {
		case operators.Conditional:
			condition, _ := state.Value(args[0].ID())
			if condition == types.True {
				return pathFromSelf(args[1], state)
			}
			return pathFromSelf(args[2], state)
		case operators.Index:
			path, readsSelf = pathFromSelf(args[0], state)
			if !readsSelf {
				return nil, false
			}
			if args[1].Kind() != ast.LiteralKind {
				return append(path, unknownKey{}), true
			}
			return append(path, args[1].AsLiteral().Value()), true
		default:
			return nil, false
		}
	default:
		return nil, false
	}
}

// isSet counts what an unknown key leads to as set, so that the expression fails with CEL's own message.
func isSet(fields map[string]any, path fieldPath) bool {
	var value any = fields
	for _, part := range path {
		switch typed := part.(type) {
		case string:
			parent, _ := value.(map[string]any)
			field, ok := parent[typed]
			if !ok {
				return false
			}
			value = field
		case int64:
			items, _ := value.([]any)
			if typed < 0 || typed >= int64(len(items)) {
				return false
			}
			value = items[typed]
		default:
			return true
		}
	}
	return true
}

// readableFields always sets spec, status, labels and annotations, so has() works on what they hold.
func (t *SelfType) readableFields(object map[string]any) map[string]any {
	metadata := map[string]any{"labels": map[string]any{}, "annotations": map[string]any{}}
	if objectMetadata, ok := object["metadata"].(map[string]any); ok {
		for _, name := range []string{"name", "namespace", "labels", "annotations"} {
			if value, isSet := objectMetadata[name]; isSet {
				metadata[name] = value
			}
		}
	}

	readable := map[string]any{"metadata": metadata, "spec": map[string]any{}, "status": map[string]any{}}
	if status, ok := object["status"].(map[string]any); ok {
		statusSchema := t.schema.Properties["status"]
		readable["status"] = withFloatsForNumbers(status, &statusSchema)
	}
	if spec, ok := object["spec"]; ok {
		specSchema := t.schema.Properties["spec"]
		readable["spec"] = withFloatsForNumbers(spec, &specSchema)
	}
	return readable
}

// withFloatsForNumbers copies a value. JSON gives 2 as an integer even where the schema says number, and
// CEL doesn't mix integers and floats.
func withFloatsForNumbers(value any, schema *apiextensionsv1.JSONSchemaProps) any {
	switch typed := value.(type) {
	case int64:
		if schema != nil && schema.Type == "number" {
			return float64(typed)
		}
	case []any:
		var itemSchema *apiextensionsv1.JSONSchemaProps
		if schema != nil && schema.Items != nil {
			itemSchema = schema.Items.Schema
		}
		items := make([]any, len(typed))
		for i, item := range typed {
			items[i] = withFloatsForNumbers(item, itemSchema)
		}
		return items
	case map[string]any:
		fields := make(map[string]any, len(typed))
		for name, field := range typed {
			fields[name] = withFloatsForNumbers(field, fieldSchema(schema, name))
		}
		return fields
	}
	return value
}

func fieldSchema(schema *apiextensionsv1.JSONSchemaProps, name string) *apiextensionsv1.JSONSchemaProps {
	if schema == nil {
		return nil
	}
	if field, ok := schema.Properties[name]; ok {
		return &field
	}
	if schema.AdditionalProperties != nil {
		return schema.AdditionalProperties.Schema
	}
	return nil
}

func (r *Renderer) toText(result ref.Val) (string, error) {
	switch result.(type) {
	case traits.Lister, traits.Mapper, types.Null:
		return "", checkCanBePartOfText(result.Type().(*types.Type))
	}
	text, ok := result.ConvertToType(types.StringType).(types.String)
	if !ok {
		return "", fmt.Errorf("a %s can't be part of text", result.Type().TypeName())
	}
	return string(text), r.addSize(len(text))
}

// toJSONValue gives only the types unstructured objects hold.
func (r *Renderer) toJSONValue(result ref.Val) (any, error) {
	if err := r.addSize(sizePerValue); err != nil {
		return nil, err
	}
	switch typed := result.(type) {
	case types.Null:
		return nil, nil
	case types.Bool:
		return bool(typed), nil
	case types.String:
		return string(typed), r.addSize(len(typed))
	case types.Int:
		return int64(typed), nil
	case types.Double:
		if math.IsNaN(float64(typed)) || math.IsInf(float64(typed), 0) {
			return nil, errors.New("the result is not a finite number")
		}
		return float64(typed), nil
	case traits.Mapper:
		return r.toJSONObject(typed)
	case traits.Lister:
		items := []any{}
		for it := typed.Iterator(); it.HasNext() == types.True; {
			item, err := r.toJSONValue(it.Next())
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
		return items, nil
	default:
		return nil, fmt.Errorf("a manifest can't hold a %s; convert it, for example with string()", result.Type().TypeName())
	}
}

func (r *Renderer) toJSONObject(result traits.Mapper) (map[string]any, error) {
	fields := map[string]any{}
	for it := result.Iterator(); it.HasNext() == types.True; {
		key := it.Next()
		name, ok := key.(types.String)
		if !ok {
			return nil, errors.New("an object's keys must be text")
		}
		field, err := r.toJSONValue(result.Get(key))
		if err != nil {
			return nil, err
		}
		if err := r.addSize(len(name)); err != nil {
			return nil, err
		}
		fields[string(name)] = field
	}
	return fields, nil
}

func (r *Renderer) addSize(size int) error {
	r.size += size
	if r.size > sizeLimitPerStep {
		return errTooLarge
	}
	return nil
}
