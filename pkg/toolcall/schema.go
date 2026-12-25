package toolcall

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
)

// ValidateJSONSchema validates input against a subset of JSON Schema
// (type, enum, string/number/object/array constraints) sufficient for tool arguments.
func ValidateJSONSchema(schemaRaw json.RawMessage, inputRaw json.RawMessage) error {
	if len(schemaRaw) == 0 {
		return nil
	}
	var schema map[string]any
	if err := json.Unmarshal(schemaRaw, &schema); err != nil {
		return fmt.Errorf("invalid tool schema: %w", err)
	}
	if len(bytes.TrimSpace(inputRaw)) == 0 {
		return nil
	}
	var input any
	dec := json.NewDecoder(bytes.NewReader(inputRaw))
	dec.UseNumber()
	if err := dec.Decode(&input); err != nil {
		return fmt.Errorf("arguments is not valid JSON: %w", err)
	}
	return validateValue(schema, input, "$")
}

// validateValue 递归校验单个 JSON 值：支持 type/enum、字符串长度与正则、数值范围、对象的 required/properties/additionalProperties 以及数组的 items/minItems/maxItems。
// path 为当前值的 JSON 路径（如 $.foo[0]），用于错误定位。
func validateValue(schema map[string]any, v any, path string) error {
	if len(schema) == 0 {
		return nil
	}

	if t, ok := schema["type"].(string); ok && t != "" {
		if !matchesType(t, v) {
			return fmt.Errorf("%s: expected %s, got %s", path, t, jsonType(v))
		}
	} else if tl, ok := schema["type"].([]any); ok && len(tl) > 0 {
		matched := false
		var expect []string
		for _, x := range tl {
			s, ok := x.(string)
			if !ok {
				continue
			}
			expect = append(expect, s)
			if matchesType(s, v) {
				matched = true
			}
		}
		if !matched {
			return fmt.Errorf("%s: expected one of %v, got %s", path, expect, jsonType(v))
		}
	}

	if enum, ok := schema["enum"].([]any); ok && len(enum) > 0 {
		found := false
		for _, e := range enum {
			if reflect.DeepEqual(normalize(e), normalize(v)) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%s: value %v is not one of the allowed enum values", path, v)
		}
	}

	if s, ok := v.(string); ok {
		if minLen, ok := toFloat(schema["minLength"]); ok && float64(len([]rune(s))) < minLen {
			return fmt.Errorf("%s: string shorter than minLength %v", path, minLen)
		}
		if maxLen, ok := toFloat(schema["maxLength"]); ok && float64(len([]rune(s))) > maxLen {
			return fmt.Errorf("%s: string longer than maxLength %v", path, maxLen)
		}
		if pat, ok := schema["pattern"].(string); ok && pat != "" {
			if re, err := regexp.Compile(pat); err == nil && !re.MatchString(s) {
				return fmt.Errorf("%s: string does not match pattern %q", path, pat)
			}
		}
	}

	if n, ok := toNumber(v); ok {
		if min, ok := toFloat(schema["minimum"]); ok && n < min {
			return fmt.Errorf("%s: %v is less than minimum %v", path, n, min)
		}
		if max, ok := toFloat(schema["maximum"]); ok && n > max {
			return fmt.Errorf("%s: %v is greater than maximum %v", path, n, max)
		}
		if min, ok := toFloat(schema["exclusiveMinimum"]); ok && n <= min {
			return fmt.Errorf("%s: %v must be greater than %v", path, n, min)
		}
		if max, ok := toFloat(schema["exclusiveMaximum"]); ok && n >= max {
			return fmt.Errorf("%s: %v must be less than %v", path, n, max)
		}
	}

	if obj, ok := v.(map[string]any); ok {
		if req, ok := schema["required"].([]any); ok {
			for _, r := range req {
				name, ok := r.(string)
				if !ok {
					continue
				}
				if _, exists := obj[name]; !exists {
					return fmt.Errorf("%s: missing required property %q", path, name)
				}
			}
		}
		props, _ := schema["properties"].(map[string]any)
		for k, val := range obj {
			if ps, ok := props[k]; ok {
				if psMap, ok := ps.(map[string]any); ok {
					if err := validateValue(psMap, val, path+"."+k); err != nil {
						return err
					}
				}
				continue
			}
			switch ap := schema["additionalProperties"].(type) {
			case bool:
				if !ap {
					return fmt.Errorf("%s: additional property %q is not allowed", path, k)
				}
			case map[string]any:
				if err := validateValue(ap, val, path+"."+k); err != nil {
					return err
				}
			}
		}
	}

	if arr, ok := v.([]any); ok {
		if minItems, ok := toFloat(schema["minItems"]); ok && float64(len(arr)) < minItems {
			return fmt.Errorf("%s: array has fewer than minItems %v", path, minItems)
		}
		if maxItems, ok := toFloat(schema["maxItems"]); ok && float64(len(arr)) > maxItems {
			return fmt.Errorf("%s: array has more than maxItems %v", path, maxItems)
		}
		if items, ok := schema["items"].(map[string]any); ok {
			for i, item := range arr {
				if err := validateValue(items, item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

// matchesType 判断值 v 是否满足 JSON Schema 类型 t；integer 要求数值为整数，未知类型一律视为匹配。
func matchesType(t string, v any) bool {
	switch t {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "number":
		_, ok := toNumber(v)
		return ok
	case "integer":
		n, ok := toNumber(v)
		return ok && n == math.Trunc(n)
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "null":
		return v == nil
	}
	return true
}

// jsonType 返回值的 JSON 类型名，用于错误信息展示；整数值的数值类型报告为 "integer"。
func jsonType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case bool:
		return "boolean"
	default:
		if n, ok := toNumber(v); ok && n == math.Trunc(n) {
			return "integer"
		}
		return "number"
	}
}

// toNumber 尝试将 json.Number 或常见数值类型转为 float64，转换失败返回 false。
func toNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

// toFloat 将 schema 中的数值约束转为 float64，nil 或其他非数值返回 false。
func toFloat(v any) (float64, bool) {
	if v == nil {
		return 0, false
	}
	return toNumber(v)
}

// normalize 递归将 json.Number 转为 float64，以便 enum 比较时与普通数值相等；无法转换的 json.Number 保留为字符串。
func normalize(v any) any {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		if err != nil {
			return n.String()
		}
		return f
	case map[string]any:
		out := make(map[string]any, len(n))
		for k, val := range n {
			out[k] = normalize(val)
		}
		return out
	case []any:
		out := make([]any, len(n))
		for i, val := range n {
			out[i] = normalize(val)
		}
		return out
	default:
		return v
	}
}
