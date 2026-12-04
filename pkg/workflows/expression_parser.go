package workflows

import "strings"

// Precedence matches the evaluator's historical split order. Equal-precedence
// comparisons associate to the right. Quoted operator text stays in its atom.
var expressionOperators = []string{" or ", " and ", " == ", " != ", " >= ", " <= ", " > ", " < "}

type expressionNode struct {
	start, end  int
	left, right int
	operator    string
}

func isComparisonOperator(operator string) bool {
	return operator != "" && operator != " or " && operator != " and "
}

// parseExpression builds a flat arena in linear time. Neither parsing nor its
// consumers use the Go call stack for user-controlled operator chains.
func parseExpression(expression string) ([]expressionNode, int) {
	var nodes []expressionNode
	var values []int
	var operators []int
	atom := func(start, end int) {
		nodes = append(nodes, expressionNode{start: start, end: end})
		values = append(values, len(nodes)-1)
	}
	reduce := func() {
		op := operators[len(operators)-1]
		operators = operators[:len(operators)-1]
		left, right := values[len(values)-2], values[len(values)-1]
		values = values[:len(values)-2]
		nodes = append(nodes, expressionNode{left: left, right: right, operator: expressionOperators[op]})
		values = append(values, len(nodes)-1)
	}
	start := 0
	var quote byte
	escaped := false
	for i := 0; i < len(expression); i++ {
		c := expression[i]
		if quote != 0 {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c != ' ' {
			continue
		}
		for precedence, operator := range expressionOperators {
			if !strings.HasPrefix(expression[i:], operator) {
				continue
			}
			atom(start, i)
			for len(operators) > 0 && operators[len(operators)-1] > precedence {
				reduce()
			}
			operators = append(operators, precedence)
			i += len(operator) - 1
			start = i + 1
			break
		}
	}
	atom(start, len(expression))
	for len(operators) > 0 {
		reduce()
	}
	return nodes, values[0]
}

func expressionNegations(body string) (string, int) {
	body = strings.TrimSpace(body)
	count := 0
	for strings.HasPrefix(body, "not ") {
		count++
		body = strings.TrimSpace(body[4:])
	}
	return body, count
}
