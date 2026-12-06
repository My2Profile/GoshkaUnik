package task

import (
	"context"
	"strings"
	"unicode/utf8"
)

type Processor interface {
	Process(ctx context.Context, input string) (*Result, error)
}

type TextAnalyzer struct{}

func (TextAnalyzer) Process(ctx context.Context, input string) (*Result, error) {

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	words := strings.Fields(input)
	runes := utf8.RuneCountInString(input)
	lines := strings.Count(input, "\n") + 1
	uniqueWords := make(map[string]struct{})
	for _, word := range words {
		uniqueWords[strings.ToLower(word)] = struct{}{}
	}
	return &Result{
		Words:       len(words),
		Runes:       runes,
		Lines:       lines,
		UniqueWords: len(uniqueWords),
	}, nil

}

var _ Processor = TextAnalyzer{}
