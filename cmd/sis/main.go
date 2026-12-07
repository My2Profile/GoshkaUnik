package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"sis/internal/task"
)

func main() {
	svc := task.NewService(task.TextAnalyzer{})
	svc.Start(3, 10, 5*time.Second) // 3 workers, queue of 10

	inputs := []string{
		"Hello Go world",
		"Go go GO",
		"line one\nline two",
		"привет мир",
	}

	var ids []int
	for _, in := range inputs {
		t, err := svc.CreateTask(in)
		if err != nil {
			fmt.Println("create:", err)
			continue
		}
		if err := svc.Submit(t.ID); err != nil {
			if errors.Is(err, task.ErrQueueFull) {
				fmt.Println("queue full, try later:", err)
			} else {
				fmt.Println("submit:", err)
			}
			continue
		}
		ids = append(ids, t.ID)
	}

	// Wait for queued tasks, but at most 5 seconds.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := svc.Shutdown(ctx); err != nil {
		fmt.Println("shutdown:", err)
	}

	for _, id := range ids {
		t, err := svc.GetTaskByID(id)
		if err != nil {
			fmt.Println("get:", err)
			continue
		}
		fmt.Printf("task %d [%s]: words=%d runes=%d lines=%d unique=%d\n",
			t.ID, t.State, t.Result.Words, t.Result.Runes, t.Result.Lines, t.Result.UniqueWords)
	}

	if err := svc.Submit(1); err != nil {
		fmt.Println("after shutdown:", err)
	}
}
