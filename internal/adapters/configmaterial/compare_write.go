package configmaterial

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/guestconfig"
	"github.com/Subyard/Subyard/internal/ports"
)

// Guest exits of a compare-and-write that left the destination as it was.
const (
	exitUnreadable = 3
	exitChanged    = 4
)

var (
	errUnobservable = errors.New("guest config files could not be observed")
)

// CompareWriteProgram is the exact guest program of raw observation and writes.
func CompareWriteProgram() string { return guestCASProgram + "\ncas_main()\n" }

// transportFailure is an exec error that is not a completed guest exit.
func transportFailure(result ports.InstanceExecResult, err error) error {
	var completed *ports.GuestExitError
	if err != nil && (!errors.As(err, &completed) || completed.Code != result.ExitCode || result.ExitCode == 0) {
		return err
	}
	return nil
}

// Observe reads each desired file of one yard once: the raw files together in
// one exec, each structured file through its own observation. A completed
// guest refusal of a file is that file's problem; only a transport failure or
// an invalid request is an error.
func Observe(ctx context.Context, executor ports.InstanceExecutor, yard domain.Context, desired []guestconfig.Desired) ([]guestconfig.File, error) {
	files := make([]guestconfig.File, len(desired))
	command := []string{"python3", "-B", "-c", CompareWriteProgram(), "observe", "/home/" + yard.DevUser}
	var raw []int
	for index, item := range desired {
		files[index] = guestconfig.File{Label: item.Label, Destination: item.Destination}
		if err := guestconfig.ValidDestination(yard.DevUser, item.Destination); err != nil {
			return nil, err
		}
		if item.Format == "" {
			raw, command = append(raw, index), append(command, item.Destination)
			continue
		}
		request, err := Request(item.Format, ModeObserve, yard.DevUser, item.Destination, yard.DevUID, item.Payload)
		if err != nil {
			return nil, fmt.Errorf("observe %s: %w", item.Label, err)
		}
		result, err := executor.Exec(ctx, yard.IncusProject, yard.YardInstanceName, request)
		if err := transportFailure(result, err); err != nil {
			return nil, fmt.Errorf("observe %s: %w", item.Label, err)
		}
		observation, err := ParseObservation(result.Stdout)
		switch {
		case result.ExitCode != 0:
			files[index].Problem = observationProblem(result.Stderr, item.Format)
		case err != nil || observation.Raw == "":
			files[index].Problem = guestconfig.ProblemUnassessed
		default:
			files[index].Token, files[index].Converged, files[index].Fingerprint = observation.Raw, observation.Converged, observation.Fingerprint
		}
	}
	if len(raw) == 0 {
		return files, nil
	}
	result, err := executor.Exec(ctx, yard.IncusProject, yard.YardInstanceName, ports.InstanceExecRequest{Command: command})
	if err := transportFailure(result, err); err != nil {
		return nil, fmt.Errorf("%w: %w", errUnobservable, err)
	}
	tokens, err := parseTokens(result, command[6:])
	for position, index := range raw {
		if err != nil {
			files[index].Problem = guestconfig.ProblemUnassessed
			continue
		}
		files[index].Token, files[index].Converged = tokens[position], tokens[position] == guestconfig.PayloadToken(desired[index].Payload)
	}
	return files, nil
}

// observationProblem is the closed cause of a guest refusal; guest text is
// matched, never rendered.
func observationProblem(stderr []byte, format string) guestconfig.Problem {
	if UnownedInvalidDestination(stderr, format) {
		return guestconfig.ProblemUnownedInvalid
	}
	return guestconfig.ProblemUnassessed
}

// parseTokens accepts exactly one valid token per requested destination.
func parseTokens(result ports.InstanceExecResult, destinations []string) ([]string, error) {
	var encoded struct {
		Files []struct {
			Destination string `json:"destination"`
			Token       string `json:"token"`
		} `json:"files"`
	}
	decoder := json.NewDecoder(bytes.NewReader(result.Stdout))
	decoder.DisallowUnknownFields()
	if result.ExitCode != 0 || decoder.Decode(&encoded) != nil || decoder.Decode(&struct{}{}) != io.EOF || len(encoded.Files) != len(destinations) {
		return nil, errUnobservable
	}
	tokens := make([]string, len(destinations))
	for index, file := range encoded.Files {
		if file.Destination != destinations[index] || !guestconfig.ValidToken(file.Token) && file.Token != guestconfig.TokenUnreadable {
			return nil, errUnobservable
		}
		tokens[index] = file.Token
	}
	return tokens, nil
}

// RawRequest replaces one unstructured destination only over the token.
func RawRequest(developer, destination string, uid int, payload []byte, expect string) (ports.InstanceExecRequest, error) {
	if err := guestconfig.ValidDestination(developer, destination); err != nil {
		return ports.InstanceExecRequest{}, err
	}
	if !guestconfig.ValidToken(expect) {
		return ports.InstanceExecRequest{}, errors.New("guest config write needs a consent token")
	}
	if uid <= 0 {
		uid = 1000
	}
	return ports.InstanceExecRequest{
		Command: []string{"python3", "-B", "-c", CompareWriteProgram(), "write", "/home/" + developer, destination,
			fmt.Sprint(uid), expect, fmt.Sprintf("%x", sha256.Sum256(payload))},
		Stdin: payload,
	}, nil
}

// Refused is file as a completed compare-and-write exec that kept the guest's
// bytes left it, and true; any other result is not a refusal.
func Refused(file guestconfig.File, result ports.InstanceExecResult, err error) (guestconfig.File, bool) {
	if transportFailure(result, err) != nil {
		return file, false
	}
	switch result.ExitCode {
	case exitUnreadable:
		file.Token, file.Problem = guestconfig.TokenUnreadable, ""
	case exitChanged:
		file.Problem = guestconfig.ProblemChanged
	default:
		return file, false
	}
	return file, true
}
