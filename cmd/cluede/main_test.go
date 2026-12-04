package main

import (
	"os"
	"testing"
)

func TestIsTerminalIsFalseForPipesFilesAndDevNull(t *testing.T) {
	t.Parallel()

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })

	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = null.Close() })

	file, err := os.Create(t.TempDir() + "/out")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = file.Close() })

	for name, stream := range map[string]*os.File{"pipe": writer, "/dev/null": null, "file": file} {
		if isTerminal(stream) {
			t.Errorf("%s reported as a terminal", name)
		}
	}
}
