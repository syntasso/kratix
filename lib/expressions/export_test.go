package expressions

type Part struct {
	Literal    string
	Expression string
}

func Parse(text string) ([]Part, error) {
	parts, err := parse(text)
	var exported []Part
	for _, p := range parts {
		exported = append(exported, Part{Literal: p.literal, Expression: p.expression})
	}
	return exported, err
}
