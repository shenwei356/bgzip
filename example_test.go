package bgzip_test

import (
	"bytes"
	"fmt"
	"io"

	"github.com/shenwei356/bgzip"
)

func Example() {
	var compressed bytes.Buffer
	w, err := bgzip.NewWriter(&compressed, -1, 2)
	if err != nil {
		panic(err)
	}
	if err := w.EnableIndex(); err != nil {
		panic(err)
	}
	if _, err := io.WriteString(w, "sample\tposition\nA\t42\n"); err != nil {
		panic(err)
	}
	if err := w.Close(); err != nil {
		panic(err)
	}

	r, err := bgzip.NewReader(bytes.NewReader(compressed.Bytes()), 1)
	if err != nil {
		panic(err)
	}
	defer r.Close()
	if err := r.SeekOffset(w.Index(), 16); err != nil {
		panic(err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		panic(err)
	}
	fmt.Print(string(data))
	// Output: A	42
}
