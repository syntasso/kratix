package expressions

import (
	"errors"
	"slices"
	"strings"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/common/types/traits"
	"github.com/google/cel-go/interpreter"
)

// sortedMapAdapter makes expressions loop over maps in the order of their keys. CEL's own order is random,
// so the same input could give a different result each time.
type sortedMapAdapter struct {
	types.Adapter
}

func (a sortedMapAdapter) NativeToValue(value any) ref.Val {
	switch typed := value.(type) {
	case map[string]any:
		return sortedMap{types.NewStringInterfaceMap(a, typed)}
	case []any:
		return types.NewDynamicList(a, typed) // its items can be maps
	default:
		return a.Adapter.NativeToValue(value)
	}
}

// sortMapLiterals does the same for maps written in an expression, which CEL makes without the adapter.
func sortMapLiterals(step interpreter.InterpretableV2) (interpreter.InterpretableV2, error) {
	if literal, ok := step.(interpreter.InterpretableConstructor); ok && literal.Type() == types.MapType {
		return sortedMapLiteral{literal}, nil
	}
	return step, nil
}

type sortedMapLiteral struct {
	interpreter.InterpretableConstructor
}

func (l sortedMapLiteral) Exec(frame *interpreter.ExecutionFrame) ref.Val {
	value := l.InterpretableConstructor.Exec(frame)
	if mapper, ok := value.(traits.Mapper); ok {
		return sortedMap{mapper}
	}
	return value
}

func (l sortedMapLiteral) Eval(vars interpreter.Activation) ref.Val {
	return l.Exec(interpreter.AsFrame(vars))
}

type sortedMap struct {
	traits.Mapper
}

func (m sortedMap) Iterator() traits.Iterator {
	var keys []ref.Val
	for it := m.Mapper.Iterator(); it.HasNext() == types.True; {
		keys = append(keys, it.Next())
	}
	slices.SortFunc(keys, compareKeys)
	return types.NewRefValList(types.DefaultTypeAdapter, keys).Iterator()
}

func compareKeys(a, b ref.Val) int {
	if comparer, ok := a.(traits.Comparer); ok {
		if order, ok := comparer.Compare(b).(types.Int); ok {
			return int(order)
		}
	}
	return strings.Compare(a.Type().TypeName(), b.Type().TypeName())
}

// checkLoopOrder refuses loops over a map that transformMap() has just made, as nothing above can sort it.
func checkLoopOrder(compiled *cel.Ast) error {
	var err error
	ast.PostOrderVisit(compiled.NativeRep().Expr(), ast.NewExprVisitor(func(expr ast.Expr) {
		if expr.Kind() != ast.ComprehensionKind {
			return
		}
		loopedOver := expr.AsComprehension().IterRange()
		if compiled.NativeRep().GetType(loopedOver.ID()).Kind() == types.MapKind && isMadeByLoop(loopedOver) {
			err = errors.New("can't loop over the result of transformMap(), as it has no fixed order; loop over the original map")
		}
	}))
	return err
}

func isMadeByLoop(expr ast.Expr) bool {
	if expr.Kind() == ast.CallKind && expr.AsCall().FunctionName() == operators.Conditional {
		return slices.ContainsFunc(expr.AsCall().Args()[1:], isMadeByLoop)
	}
	return expr.Kind() == ast.ComprehensionKind
}
