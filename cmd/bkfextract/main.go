package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	mtf "github.com/pbs-plus/go-mtf"
)

func safePath(root, name string) (string, error) {
	// MTF paths use forward slashes.
	// Normalize Windows paths.
        name = strings.ReplaceAll(name, "\\", "/")

        // Strip Windows drive letters (C:, D:, etc.).
        if len(name) >= 2 &&
        	((name[0] >= 'A' && name[0] <= 'Z') ||
        		(name[0] >= 'a' && name[0] <= 'z')) &&
        	name[1] == ':' {
        	name = name[2:]
        }

        // Remove leading slashes.
        name = strings.TrimLeft(name, "/")

	clean := filepath.Clean(filepath.FromSlash(name))

	if clean == "." || filepath.IsAbs(clean) || clean == ".." ||
		strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("unsafe archive path: %s", name)
	}

	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}

	dest := filepath.Join(rootAbs, clean)

	rel, err := filepath.Rel(rootAbs, dest)
	if err != nil || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path escapes destination: %s", name)
	}

	return dest, nil
}

func main() {
	input := flag.String("i", "", "Input BKF file")
	output := flag.String("o", "extracted", "Extraction directory")
	listOnly := flag.Bool("list", false, "List contents without extracting")

	flag.Parse()

	if *input == "" {
		flag.Usage()
		os.Exit(1)
	}

	r, err := mtf.Open(*input)
	if err != nil {
		log.Fatal(err)
	}
	defer r.Close()

	var files, directories int
	var totalBytes int64

	if !*listOnly {
		if err := os.MkdirAll(*output, 0755); err != nil {
			log.Fatal(err)
		}
	}

	fmt.Printf("Reading BKF: %s\n\n", *input)

	for {
		b, err := r.Next()

		if err == io.EOF {
			break
		}

		if err != nil {
			log.Fatalf("Error reading BKF: %v", err)
		}

		switch b.Kind {

		case mtf.KindMedia:
			fmt.Printf("\n[MEDIA] %s (sequence %d)\n",
				b.Tape.Name, b.Tape.Sequence)

		case mtf.KindSet:
			fmt.Printf("\n[DATA SET] %s\n", b.Set.Name)

		case mtf.KindSetEnd:
			fmt.Println("[END DATA SET]")

		case mtf.KindEntry:
			h := b.Header

			switch h.Type {

			case mtf.EntryVolume:
				fmt.Printf("[VOLUME] %s\n", h.Name)

			case mtf.EntryDirectory:
				fmt.Printf("[DIR]  %s\n", h.Name)
				directories++

				if !*listOnly {
					dest, err := safePath(*output, h.Name)
					if err != nil {
						log.Printf("Skipping directory: %v", err)
						continue
					}

					if err := os.MkdirAll(dest, 0755); err != nil {
						log.Printf("Cannot create directory %s: %v",
							dest, err)
					}
				}

			case mtf.EntryFile:
				fmt.Printf("[FILE]  %s (%d bytes)\n",
					h.Name, h.Size)

				files++
				totalBytes += h.Size

				if *listOnly {
					continue
				}

				dest, err := safePath(*output, h.Name)
				if err != nil {
					log.Printf("Skipping file: %v", err)

					// Drain the current entry before continuing.
					if _, drainErr := io.Copy(io.Discard, r); drainErr != nil {
						log.Fatalf("Error draining entry: %v", drainErr)
					}
					continue
				}

				if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
					log.Fatalf("Cannot create parent directory: %v", err)
				}

				out, err := os.Create(dest)
				if err != nil {
					log.Fatalf("Cannot create %s: %v", dest, err)
				}
				n, copyErr := io.Copy(out, r)
				closeErr := out.Close()

				if copyErr != nil {
					fmt.Printf(
                                            "\n[READ ERROR] %s\n"+
                                            "  Expected size: %d bytes\n"+
                                            "  Read size:     %d bytes\n"+
                                            "  Reader offset: %d\n"+
                                            "  Error:         %v\n",
                                        h.Name,
                                        h.Size,
                                        n,
                                        r.Position(),
                                        copyErr,
                                    )
				}

				if closeErr != nil {
					log.Fatalf("Cannot close %s: %v", dest, closeErr)
				}

				if !h.ModTime.IsZero() {
					if err := os.Chtimes(dest, h.ModTime, h.ModTime); err != nil {
						log.Printf("Warning: cannot set timestamp: %v", err)
					}
				}

				if r.TruncatedByEOTM() {
                                    fmt.Println("\nWARNING: Backup spans additional media.")
                                    fmt.Println("The current BKF file does not contain the complete backup.")
                                }
			}
		}
	}

	fmt.Println("\n========== SUMMARY ==========")
	fmt.Printf("Files:       %d\n", files)
	fmt.Printf("Directories: %d\n", directories)
	fmt.Printf("Total size:  %d bytes\n", totalBytes)

	if !*listOnly {
		fmt.Printf("Destination: %s\n", *output)
	}

	fmt.Println("==============================")
}
