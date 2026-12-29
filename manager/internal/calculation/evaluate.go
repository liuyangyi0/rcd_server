package calculation

import (
	"errors"
	"fmt"
	"math"
	"time"

	"rcd_manager/internal/domain"
)

const (
	floatEqualityEpsilon = 1e-9
	// 2^63 is exact in IEEE 754 float64, while float64(math.MaxInt64) rounds up
	// to 2^63. Integer conversion must reject values >= 2^63 to avoid overflow.
	i64UpperBoundFloat64 = float64(uint64(1) << 63)
)

type valueKind uint8

const (
	valueInt valueKind = iota
	valueBool
	valueFloat
)

type evalValue struct {
	kind     valueKind
	integer  int64
	boolean  bool
	floating float64
}

func intValue(value int64) evalValue     { return evalValue{kind: valueInt, integer: value} }
func boolValue(value bool) evalValue     { return evalValue{kind: valueBool, boolean: value} }
func floatValue(value float64) evalValue { return evalValue{kind: valueFloat, floating: value} }

func checkFinite(value float64) (float64, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("non-finite floating value %v", value)
	}
	return value, nil
}

func checkValueFinite(value evalValue) (evalValue, error) {
	if value.kind == valueFloat {
		if _, err := checkFinite(value.floating); err != nil {
			return evalValue{}, err
		}
	}
	return value, nil
}

func (v evalValue) asBool() (bool, error) {
	switch v.kind {
	case valueBool:
		return v.boolean, nil
	case valueInt:
		return v.integer != 0, nil
	default:
		f, err := checkFinite(v.floating)
		if err != nil {
			return false, err
		}
		return f != 0, nil
	}
}
func (v evalValue) asFloat() float64 {
	switch v.kind {
	case valueBool:
		if v.boolean {
			return 1
		}
		return 0
	case valueInt:
		return float64(v.integer)
	default:
		return v.floating
	}
}
func (v evalValue) asInteger() (int64, error) {
	switch v.kind {
	case valueInt:
		return v.integer, nil
	case valueBool:
		if v.boolean {
			return 1, nil
		}
		return 0, nil
	default:
		f, err := checkFinite(v.floating)
		if err != nil {
			return 0, err
		}
		if math.Trunc(f) != f || f < float64(math.MinInt64) || f >= i64UpperBoundFloat64 {
			return 0, fmt.Errorf("floating value %v is not an i64 integer", f)
		}
		return int64(f), nil
	}
}

type operand struct {
	value               evalValue
	status              domain.StatusCode
	sourceTimestamp     time.Time
	communicationInputs []string
}

var errDivisionByZero = errors.New("division by zero")

func eval(expr *expression, variables map[string]operand) (operand, error) {
	switch expr.kind {
	case exprLiteral:
		value, err := checkValueFinite(expr.value)
		if err != nil {
			return operand{}, err
		}
		return operand{value: value, status: domain.StatusGood}, nil
	case exprVariable:
		value, exists := variables[expr.name]
		if !exists {
			return operand{}, fmt.Errorf("variable %q is missing", expr.name)
		}
		return value, nil
	case exprUnary:
		value, err := eval(expr.left, variables)
		if err != nil {
			return value, err
		}
		value.value, err = evalUnary(expr.unary, value.value)
		return value, err
	case exprBinary:
		left, err := eval(expr.left, variables)
		if err != nil {
			return left, err
		}
		if expr.binary == opAnd {
			truthy, boolErr := left.value.asBool()
			if boolErr != nil {
				return left, boolErr
			}
			if !truthy {
				left.value = boolValue(false)
				return left, nil
			}
		}
		if expr.binary == opOr {
			truthy, boolErr := left.value.asBool()
			if boolErr != nil {
				return left, boolErr
			}
			if truthy {
				left.value = boolValue(true)
				return left, nil
			}
		}
		right, err := eval(expr.right, variables)
		combined := operand{
			status:              worseStatus(left.status, right.status),
			sourceTimestamp:     laterTime(left.sourceTimestamp, right.sourceTimestamp),
			communicationInputs: mergeSortedUniqueStrings(left.communicationInputs, right.communicationInputs),
		}
		if err != nil {
			return combined, err
		}
		result, err := evalBinary(expr.binary, left.value, right.value)
		if err != nil {
			// Keep the metadata of inputs that were actually evaluated. The
			// runner replaces only the value/status with the configured fallback.
			return combined, err
		}
		combined.value = result
		return combined, nil
	case exprIf:
		condition, err := eval(expr.condition, variables)
		if err != nil {
			return condition, err
		}
		truthy, err := condition.value.asBool()
		if err != nil {
			return condition, err
		}
		branch := expr.elseBranch
		if truthy {
			branch = expr.thenBranch
		}
		selected, err := eval(branch, variables)
		if err != nil {
			selected.status = worseStatus(condition.status, selected.status)
			selected.sourceTimestamp = laterTime(condition.sourceTimestamp, selected.sourceTimestamp)
			selected.communicationInputs = mergeSortedUniqueStrings(condition.communicationInputs, selected.communicationInputs)
			return selected, err
		}
		selected.status = worseStatus(condition.status, selected.status)
		selected.sourceTimestamp = laterTime(condition.sourceTimestamp, selected.sourceTimestamp)
		selected.communicationInputs = mergeSortedUniqueStrings(condition.communicationInputs, selected.communicationInputs)
		return selected, nil
	default:
		return operand{}, errors.New("unknown expression node")
	}
}

// mergeSortedUniqueStrings combines immutable, sorted provenance lists without
// losing the original acquisition point behind a chain of calculated values.
func mergeSortedUniqueStrings(left, right []string) []string {
	if len(left) == 0 {
		return append([]string(nil), right...)
	}
	if len(right) == 0 {
		return append([]string(nil), left...)
	}
	result := make([]string, 0, len(left)+len(right))
	for i, j := 0, 0; i < len(left) || j < len(right); {
		switch {
		case i >= len(left):
			result = append(result, right[j:]...)
			return result
		case j >= len(right):
			result = append(result, left[i:]...)
			return result
		case left[i] < right[j]:
			result = append(result, left[i])
			i++
		case right[j] < left[i]:
			result = append(result, right[j])
			j++
		default:
			result = append(result, left[i])
			i++
			j++
		}
	}
	return result
}

func evalUnary(operator unaryOp, value evalValue) (evalValue, error) {
	switch operator {
	case opNot:
		truthy, err := value.asBool()
		if err != nil {
			return evalValue{}, err
		}
		return boolValue(!truthy), nil
	case opBitNot:
		integer, err := value.asInteger()
		if err != nil {
			return evalValue{}, err
		}
		return intValue(^integer), nil
	default:
		if value.kind == valueFloat {
			neg, err := checkFinite(-value.floating)
			if err != nil {
				return evalValue{}, err
			}
			return floatValue(neg), nil
		}
		integer, err := value.asInteger()
		if err != nil {
			return evalValue{}, err
		}
		if integer == math.MinInt64 {
			return evalValue{}, errors.New("integer negation overflow")
		}
		return intValue(-integer), nil
	}
}

func evalBinary(operator binaryOp, left, right evalValue) (evalValue, error) {
	switch operator {
	case opAnd:
		truthy, err := right.asBool()
		if err != nil {
			return evalValue{}, err
		}
		return boolValue(truthy), nil
	case opOr:
		truthy, err := right.asBool()
		if err != nil {
			return evalValue{}, err
		}
		return boolValue(truthy), nil
	case opEq:
		return boolValue(equalValues(left, right)), nil
	case opNotEq:
		return boolValue(!equalValues(left, right)), nil
	case opLt, opGt, opLtEq, opGtEq:
		return boolValue(compareOrdered(operator, left, right)), nil
	case opDiv:
		lf, err := checkFinite(left.asFloat())
		if err != nil {
			return evalValue{}, err
		}
		rf, err := checkFinite(right.asFloat())
		if err != nil {
			return evalValue{}, err
		}
		if rf == 0 {
			return evalValue{}, errDivisionByZero
		}
		res, err := checkFinite(lf / rf)
		if err != nil {
			return evalValue{}, err
		}
		return floatValue(res), nil
	case opMod:
		if left.kind == valueFloat || right.kind == valueFloat {
			lf, err := checkFinite(left.asFloat())
			if err != nil {
				return evalValue{}, err
			}
			rf, err := checkFinite(right.asFloat())
			if err != nil {
				return evalValue{}, err
			}
			if rf == 0 {
				return evalValue{}, errDivisionByZero
			}
			res, err := checkFinite(math.Mod(lf, rf))
			if err != nil {
				return evalValue{}, err
			}
			return floatValue(res), nil
		}
		li, err := left.asInteger()
		if err != nil {
			return evalValue{}, err
		}
		ri, err := right.asInteger()
		if err != nil {
			return evalValue{}, err
		}
		if ri == 0 {
			return evalValue{}, errDivisionByZero
		}
		if li == math.MinInt64 && ri == -1 {
			return evalValue{}, errors.New("integer remainder overflow")
		}
		return intValue(li % ri), nil
	case opAdd, opSub, opMul:
		if left.kind == valueFloat || right.kind == valueFloat {
			lf, err := checkFinite(left.asFloat())
			if err != nil {
				return evalValue{}, err
			}
			rf, err := checkFinite(right.asFloat())
			if err != nil {
				return evalValue{}, err
			}
			var raw float64
			switch operator {
			case opAdd:
				raw = lf + rf
			case opSub:
				raw = lf - rf
			default:
				raw = lf * rf
			}
			res, err := checkFinite(raw)
			if err != nil {
				return evalValue{}, err
			}
			return floatValue(res), nil
		}
		li, err := left.asInteger()
		if err != nil {
			return evalValue{}, err
		}
		ri, err := right.asInteger()
		if err != nil {
			return evalValue{}, err
		}
		switch operator {
		case opAdd:
			value, ok := checkedAdd(li, ri)
			if !ok {
				return evalValue{}, errors.New("integer addition overflow")
			}
			return intValue(value), nil
		case opSub:
			value, ok := checkedSub(li, ri)
			if !ok {
				return evalValue{}, errors.New("integer subtraction overflow")
			}
			return intValue(value), nil
		default:
			value, ok := checkedMul(li, ri)
			if !ok {
				return evalValue{}, errors.New("integer multiplication overflow")
			}
			return intValue(value), nil
		}
	default:
		li, err := left.asInteger()
		if err != nil {
			return evalValue{}, err
		}
		ri, err := right.asInteger()
		if err != nil {
			return evalValue{}, err
		}
		switch operator {
		case opBitAnd:
			return intValue(li & ri), nil
		case opBitOr:
			return intValue(li | ri), nil
		case opBitXor:
			return intValue(li ^ ri), nil
		case opShiftLeft, opShiftRight:
			if ri < 0 {
				return evalValue{}, fmt.Errorf("shift %d cannot be negative", ri)
			}
			if ri > 63 {
				ri = 63
			}
			if operator == opShiftLeft {
				return intValue(li << uint(ri)), nil
			}
			return intValue(li >> uint(ri)), nil
		}
	}
	return evalValue{}, errors.New("unsupported binary operator")
}

func checkedAdd(a, b int64) (int64, bool) {
	if b > 0 && a > math.MaxInt64-b || b < 0 && a < math.MinInt64-b {
		return 0, false
	}
	return a + b, true
}
func checkedSub(a, b int64) (int64, bool) {
	if b < 0 && a > math.MaxInt64+b || b > 0 && a < math.MinInt64+b {
		return 0, false
	}
	return a - b, true
}
func checkedMul(a, b int64) (int64, bool) {
	if a == 0 || b == 0 {
		return 0, true
	}
	if a == -1 && b == math.MinInt64 || b == -1 && a == math.MinInt64 {
		return 0, false
	}
	value := a * b
	return value, value/b == a
}

func boolToInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func compareInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func equalValues(left, right evalValue) bool {
	if left.kind == valueBool && right.kind == valueBool {
		return left.boolean == right.boolean
	}
	if left.kind == valueInt && right.kind == valueInt {
		return left.integer == right.integer
	}
	if left.kind == valueInt && right.kind == valueBool {
		return left.integer == boolToInt64(right.boolean)
	}
	if left.kind == valueBool && right.kind == valueInt {
		return boolToInt64(left.boolean) == right.integer
	}
	return math.Abs(left.asFloat()-right.asFloat()) <= floatEqualityEpsilon
}

func compareOrdered(operator binaryOp, left, right evalValue) bool {
	if left.kind != valueFloat && right.kind != valueFloat {
		var li, ri int64
		if left.kind == valueBool {
			li = boolToInt64(left.boolean)
		} else {
			li = left.integer
		}
		if right.kind == valueBool {
			ri = boolToInt64(right.boolean)
		} else {
			ri = right.integer
		}
		cmp := compareInt64(li, ri)
		switch operator {
		case opLt:
			return cmp < 0
		case opGt:
			return cmp > 0
		case opLtEq:
			return cmp <= 0
		case opGtEq:
			return cmp >= 0
		default:
			return false
		}
	}
	lf, rf := left.asFloat(), right.asFloat()
	switch operator {
	case opLt:
		return lf < rf
	case opGt:
		return lf > rf
	case opLtEq:
		return lf <= rf
	case opGtEq:
		return lf >= rf
	default:
		return false
	}
}

func laterTime(left, right time.Time) time.Time {
	if right.After(left) {
		return right
	}
	return left
}

func worseStatus(left, right domain.StatusCode) domain.StatusCode {
	// Good subcodes and information bits do not raise severity. Preserve the
	// existing informative Good code when the other input is plain Good,
	// without combining distinct UA subcodes into a fabricated status.
	if left.IsGood() && right.IsGood() && left == domain.StatusGood {
		return right
	}
	if statusPriority(right) > statusPriority(left) {
		return right
	}
	return left
}
func statusPriority(status domain.StatusCode) int {
	if status.IsGood() {
		return 0
	}
	if status.IsUncertain() {
		return 1
	}
	switch status.BaseCode() {
	case domain.StatusBadWaitingInitialData:
		return 2
	case domain.StatusBadNoCommunication:
		return 3
	case domain.StatusBadConfigurationError:
		return 5
	case domain.StatusBadOutOfService:
		return 6
	default:
		if status.IsBad() {
			return 4
		}
		return 1
	}
}
