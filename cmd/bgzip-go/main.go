// Command bgzip-go compresses, decompresses, verifies and indexes BGZF streams.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/shenwei356/bgzip"
)

const usage = `Usage: bgzip-go [options] [FILE|-]

Compress FILE to FILE.gz, or read stdin and write stdout. Input files are kept.
  -c, --stdout              write to stdout
  -d, --decompress          decompress BGZF
  -f, --force               replace existing output files
  -o, --output FILE         write data to FILE
  -@, --threads N           codec workers (default 1)
  -l, --compress-level N    DEFLATE level -1 (default), or 0 to 9
  -i, --index               create a .gzi index while compressing
  -I, --index-name FILE     use FILE for the .gzi index
  -r, --reindex             rebuild a .gzi index using up to -@ workers
  -b, --offset N            start at uncompressed byte N using a .gzi index
  -s, --size N              decompress up to N bytes
  -t, --test                verify integrity including the final EOF block
  -h, --help                show this help

-b and -s default to stdout. A .gzi index defaults to the BGZF file name
plus .gzi. Use -I when generating an index for compressed stdout.
Use -fi to replace a compressed output together with its existing .gzi.
`

// options holds parsed flags and the effective input, data and index paths.
// An empty data or input path denotes a standard stream.
type options struct {
	stdout, decompress, force, index, reindex, verify bool
	level, threads                                    int
	offset, size                                      int64
	seek, limited                                     bool
	input, output, indexName                          string
}

// splitFlags expands boolean clusters such as -dc and attached arguments such as -@4.
func splitFlags(args []string) []string {
	var expanded []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" || arg == "-" || !strings.HasPrefix(arg, "-") {
			return append(expanded, args[i:]...)
		}
		if strings.HasPrefix(arg, "--") || strings.Contains(arg, "=") || len(arg) < 3 {
			expanded = append(expanded, arg)
			if takesValue(arg) && i+1 < len(args) {
				i++
				expanded = append(expanded, args[i])
			}
			continue
		}
		for j := 1; j < len(arg); j++ {
			f := "-" + arg[j:j+1]
			expanded = append(expanded, f)
			if takesValue(f) {
				if j+1 < len(arg) {
					expanded = append(expanded, arg[j+1:])
				} else if i+1 < len(args) {
					i++
					expanded = append(expanded, args[i])
				}
				break
			}
		}
	}
	return expanded
}

func takesValue(f string) bool {
	switch f {
	case "-o", "--output", "-l", "--compress-level", "-@", "--threads",
		"-I", "--index-name", "-b", "--offset", "-s", "--size":
		return true
	}
	return false
}

func parse(args []string) (options, error) {
	var o options
	fs := flag.NewFlagSet("bgzip-go", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	for _, b := range []struct {
		p           *bool
		short, long string
	}{
		{&o.stdout, "c", "stdout"}, {&o.decompress, "d", "decompress"},
		{&o.force, "f", "force"}, {&o.index, "i", "index"},
		{&o.reindex, "r", "reindex"}, {&o.verify, "t", "test"},
	} {
		fs.BoolVar(b.p, b.short, false, "")
		fs.BoolVar(b.p, b.long, false, "")
	}
	for _, s := range []string{"l", "compress-level"} {
		fs.IntVar(&o.level, s, -1, "")
	}
	for _, s := range []string{"@", "threads"} {
		fs.IntVar(&o.threads, s, 1, "")
	}
	for _, s := range []string{"o", "output"} {
		fs.StringVar(&o.output, s, "", "")
	}
	for _, s := range []string{"I", "index-name"} {
		fs.StringVar(&o.indexName, s, "", "")
	}
	for _, s := range []string{"b", "offset"} {
		fs.Int64Var(&o.offset, s, 0, "")
	}
	for _, s := range []string{"s", "size"} {
		fs.Int64Var(&o.size, s, 0, "")
	}
	if err := fs.Parse(splitFlags(args)); err != nil {
		return o, err
	}
	if fs.NArg() > 1 {
		return o, errors.New("expected at most one input file")
	}
	if path := fs.Arg(0); path != "-" {
		o.input = path
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "b", "offset":
			o.seek = true
		case "s", "size":
			o.limited = true
		}
	})
	o.decompress = o.decompress || o.seek || o.limited
	if o.threads < 1 || o.level < -1 || o.level > 9 || o.offset < 0 || o.size < 0 {
		return o, errors.New("threads must be positive, level must be -1 to 9, offset and size must be nonnegative")
	}
	if o.seek && o.input == "" {
		return o, errors.New("--offset requires a seekable input file")
	}
	if o.stdout && o.output != "" {
		return o, errors.New("choose either --stdout or --output")
	}
	if o.reindex && o.verify || (o.reindex || o.verify) && (o.index || o.decompress || o.output != "" || o.stdout) {
		return o, errors.New("--test and --reindex each require a separate operation")
	}
	if o.index && o.decompress {
		return o, errors.New("--index requires compression")
	}
	if o.indexName != "" && !(o.index || o.reindex || o.seek) {
		return o, errors.New("--index-name requires --index, --reindex or --offset")
	}

	if o.output == "-" {
		o.output, o.stdout = "", true
	}
	if o.output == "" && o.input != "" && !(o.stdout || o.reindex || o.verify || o.seek || o.limited) {
		if o.decompress {
			ext := filepath.Ext(o.input)
			switch ext {
			case ".gz", ".bgz", ".bgzf":
				o.output = strings.TrimSuffix(o.input, ext)
			default:
				return o, errors.New("unknown compressed suffix; specify --output or --stdout")
			}
		} else {
			o.output = o.input + ".gz"
		}
	}
	if (o.index || o.reindex || o.seek) && o.indexName == "" {
		base := o.input
		if o.index {
			base = o.output
		}
		if base == "" {
			return o, errors.New("specify --index-name for a standard stream")
		}
		o.indexName = base + ".gzi"
	}
	return o, nil
}

func readIndex(name string) (*bgzip.Index, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return bgzip.ReadIndex(f)
}

// process applies the requested codec operation. File publication is handled by run.
func (o options) process(src io.Reader, dst, indexDst io.Writer) error {
	if o.reindex {
		idx, err := bgzip.BuildIndexWithThreads(src, o.threads)
		if err != nil {
			return err
		}
		_, err = idx.WriteTo(indexDst)
		return err
	}
	if o.verify || o.decompress {
		r, err := bgzip.NewReader(src, o.threads)
		if err != nil {
			return err
		}
		defer r.Close()
		if o.verify {
			return r.Verify()
		}
		if o.seek {
			idx, err := readIndex(o.indexName)
			if err != nil {
				return err
			}
			if err := r.SeekOffset(idx, o.offset); err != nil {
				return err
			}
		}
		var input io.Reader = r
		if o.limited {
			input = io.LimitReader(r, o.size)
		}
		_, err = io.Copy(dst, input)
		return err
	}

	w, err := bgzip.NewWriter(dst, o.level, o.threads)
	if err != nil {
		return err
	}
	if o.index {
		if err := w.EnableIndex(); err != nil {
			return err
		}
	}
	_, err = io.Copy(w, src)
	err = w.CloseWithError(err)
	if err == nil && o.index {
		_, err = w.Index().WriteTo(indexDst)
	}
	return err
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	o, err := parse(args)
	if errors.Is(err, flag.ErrHelp) {
		_, err = io.WriteString(stdout, usage)
		return err
	}
	if err != nil {
		return err
	}
	var src io.Reader = stdin
	if o.input != "" {
		f, err := os.Open(o.input)
		if err != nil {
			return err
		}
		defer f.Close()
		src = f
	}

	// Redirection may also make stdin or stdout an alias of a named file.
	var inFile, outFile *os.File
	if o.input == "" {
		inFile, _ = stdin.(*os.File)
	}
	if o.output == "" && !o.reindex && !o.verify {
		outFile, _ = stdout.(*os.File)
	}
	if err := distinctPaths(inFile, outFile, o.input, o.output, o.indexName); err != nil {
		return err
	}
	if err := o.checkOutputIndex(); err != nil {
		return err
	}
	names := []string{o.output}
	if o.index || o.reindex {
		names = append(names, o.indexName)
	}
	var files []*stagedFile
	defer func() {
		for _, f := range files {
			f.cleanup()
		}
	}()
	var indexDst io.Writer
	for i, name := range names {
		if name == "" {
			continue
		}
		f, err := stage(name, o.force)
		if err != nil {
			return err
		}
		files = append(files, f)
		if i == 0 {
			stdout = f.file
		} else {
			indexDst = f.file
		}
	}
	if err := o.process(src, stdout, indexDst); err != nil {
		return err
	}
	// A default index may have appeared while the compressor was running.
	if err := o.checkOutputIndex(); err != nil {
		return err
	}
	return publish(files)
}

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "bgzip-go:", err)
		os.Exit(1)
	}
}
