package eventlogger

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"

	log "github.com/sirupsen/logrus"
)

// We use 16MB as the default max size for a job log.
// This default value is used when the job request doesn't specify a limit.
const DefaultMaxSizeInBytes = 16777216

type FileBackend struct {
	path           string
	file           *os.File
	maxSizeInBytes int
}

func NewFileBackend(path string, maxSizeInBytes int) (*FileBackend, error) {
	return &FileBackend{path: path, maxSizeInBytes: maxSizeInBytes}, nil
}

func (l *FileBackend) Open() error {
	file, err := os.Create(l.path)
	if err != nil {
		return nil
	}

	l.file = file

	return nil
}

func (l *FileBackend) Write(event interface{}) error {
	_, err := l.write(event)
	return err
}

// write appends one event as a JSON line and returns the bytes written.
func (l *FileBackend) write(event interface{}) (int, error) {
	jsonBytes, err := json.Marshal(event)
	if err != nil {
		return 0, err
	}
	jsonBytes = append(jsonBytes, '\n')

	n, err := l.file.Write(jsonBytes)
	if err != nil {
		return n, err
	}

	log.Debugf("%s", jsonBytes)

	return n, nil
}

func (l *FileBackend) Close() error {
	return l.CloseWithOptions(CloseOptions{})
}

func (l *FileBackend) CloseWithOptions(options CloseOptions) error {
	err := l.file.Close()
	if err != nil {
		log.Errorf("Error closing file %s: %v\n", l.file.Name(), err)
		return err
	}

	if options.OnClose != nil {
		fileInfo, err := os.Stat(l.file.Name())
		if err != nil {
			log.Errorf("Couldn't stat file '%s': %v", l.file.Name(), err)
		} else {
			trimmed := fileInfo.Size() >= int64(l.maxSizeInBytes)
			log.Debugf(
				"Log file has %d bytes - max bytes allowed are %d - trimmed=%v",
				fileInfo.Size(),
				int64(l.maxSizeInBytes),
				trimmed,
			)

			options.OnClose(trimmed)
		}
	}

	log.Debugf("Removing %s\n", l.file.Name())
	if err := os.Remove(l.file.Name()); err != nil {
		log.Errorf("Error removing logger file %s: %v\n", l.file.Name(), err)
		return err
	}

	return nil
}

func (l *FileBackend) Iterate(fn func([]byte) error) error {
	fd, err := os.OpenFile(l.path, os.O_RDONLY, 0600)
	if err != nil {
		return fmt.Errorf("error opening file '%s': %v", l.path, err)
	}

	defer fd.Close()

	// No bufio.Scanner here: its 64 KB token limit is smaller than a full
	// cmd_output event (64 KB of output, JSON-escaped, plus the envelope).
	reader := bufio.NewReader(fd)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return err
		}

		line = bytes.TrimSuffix(line, []byte("\n"))
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) > 0 {
			if fnErr := fn(line); fnErr != nil {
				return fmt.Errorf("error processing event: %v", fnErr)
			}
		}

		if err == io.EOF {
			return nil
		}
	}
}

func (l *FileBackend) Read(startingLineNumber, maxLines int, writer io.Writer) (int, error) {
	fd, err := os.OpenFile(l.path, os.O_RDONLY, 0600)
	if err != nil {
		return startingLineNumber, err
	}

	reader := bufio.NewReader(fd)
	lineNumber := 0
	linesStreamed := 0

	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if err != io.EOF {
				_ = fd.Close()
				return lineNumber, err
			}

			break
		}

		// If current line is before the starting line we are after, we just skip it.
		if lineNumber < startingLineNumber {
			lineNumber++
			continue
		}

		// Otherwise, we advance to the next line and stream the current line.
		lineNumber++
		_, err = fmt.Fprint(writer, line)
		if err != nil {
			_ = fd.Close()
			return lineNumber, err
		}
		linesStreamed++

		// if we have streamed the number of lines we want, we stop.
		if linesStreamed == maxLines {
			break
		}
	}

	return lineNumber, fd.Close()
}
