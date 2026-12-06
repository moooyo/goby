package media

import (
	"context"
	"errors"
	"io"
	"os/exec"
)

// RunProcessStdout owns admission, the stdout pipe, one synchronous parser call
// and the actual child/copier join for a fresh command. The parser must bound
// its own output and return after reading EOF, or return an error to request
// cancellation. It must not retain the reader or launch unjoined consumers.
func RunProcessStdout(ctx context.Context, command *exec.Cmd, parse func(io.Reader) error) (parseErr, waitErr, startErr error) {
	return runMediaStdout(ctx, command, parse)
}

func runMediaStdout(ctx context.Context, command *exec.Cmd, parse func(io.Reader) error) (parseErr, waitErr, startErr error) {
	if ctx == nil || command == nil || parse == nil {
		return nil, nil, errBackgroundProcessInput
	}
	reader, err := command.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	process, err := startMediaProcess(ctx, command)
	if err != nil {
		if process != nil {
			err = errors.Join(err, process.Close())
		}
		_ = reader.Close()
		return nil, nil, err
	}
	if process == nil {
		_ = reader.Close()
		return nil, nil, ErrProcessRetirementUnknown
	}
	defer func() { waitErr = errors.Join(waitErr, process.Close()) }()
	parseErr = parse(reader)
	if parseErr != nil && command.Cancel != nil {
		_ = command.Cancel()
	}
	waitErr = process.Wait()
	return parseErr, waitErr, nil
}
