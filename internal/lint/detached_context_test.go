package lint

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestDetachedContextReportsOnlyContextsThatDropTheCallers(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

import (
	"context"
	"net/http"
	"time"
)

func Fetch(ctx context.Context) error {
	return send(context.Background())
}

func Serve(w http.ResponseWriter, r *http.Request) {
	_ = send(context.TODO())
}

func Watch(ctx context.Context) {
	go func() {
		_ = send(context.Background())
	}()
}

func Sync(ctx context.Context) error {
	return poll()
}

func poll() error {
	return send(context.Background())
}

func Start() error {
	return send(context.Background())
}

func cleanup(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()

	return send(ctx)
}

func Close(ctx context.Context) error {
	return cleanup(ctx)
}

func send(ctx context.Context) error {
	return ctx.Err()
}
`)
	writeFile(t, filepath.Join(tmp, "cmd", "app", "main.go"), `package main

import "context"

func main() {
	_ = context.Background()
}
`)
	writeFile(t, filepath.Join(tmp, "sample_test.go"), `package sample

import (
	"context"
	"testing"
)

func TestSend(t *testing.T) {
	_ = send(context.Background())
}
`)

	var got []string

	for _, issue := range lintInDir(t, tmp) {
		if issue.Kind == "detached_context" {
			got = append(got, issue.Message)
		}
	}

	want := []string{
		`"Fetch" calls context.Background() but already has a context (ctx); derive from it`,
		`"Serve" calls context.TODO() but already has a context (r.Context()); derive from it`,
		`"Watch" calls context.Background() but already has a context (ctx); derive from it`,
		`"poll" calls context.Background() but its caller "Sync" has a context; take it as a parameter`,
	}

	slices.Sort(got)
	slices.Sort(want)

	if !slices.Equal(got, want) {
		t.Fatalf("detached_context findings:\ngot  %q\nwant %q", got, want)
	}
}
