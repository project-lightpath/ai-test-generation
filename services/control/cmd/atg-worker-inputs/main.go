package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
)

func main() { os.Exit(mainCode()) }

func mainCode() int {
	requestPath := flag.String("request", "-", "dispatch envelope file, or - for stdin")
	requestJSON := flag.String("request-json", "", "dispatch envelope containing artifact references only")
	receiptPath := flag.String("receipt-file", "", "write the receipt to this file instead of stdout")
	workspaceParent := flag.String("prepare-workspace", "", "stage approved execution inputs beneath this worker-owned directory instead of verifying only")
	flag.Parse()
	if flag.NArg() != 0 || (*requestPath != "-" && *requestJSON != "") {
		flag.Usage()
		return 2
	}
	var input io.ReadCloser = os.Stdin
	if *requestJSON != "" {
		input = io.NopCloser(strings.NewReader(*requestJSON))
	} else if *requestPath != "-" {
		file, err := os.Open(*requestPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "cannot open dispatch envelope")
			return 1
		}
		defer file.Close()
		input = file
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	timeout := 30 * time.Second
	if *workspaceParent != "" {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stopRead := context.AfterFunc(ctx, func() { _ = input.Close() })
	defer stopRead()
	output := io.Writer(os.Stdout)
	if *receiptPath != "" {
		output = receiptFile(*receiptPath)
	}
	var err error
	if *workspaceParent == "" {
		err = verifyInputs(ctx, input, output)
	} else {
		err = prepareWorkspace(ctx, input, output, *workspaceParent, os.Getenv("ATG_WORKER_EXECUTION_IMAGE_DIGEST"))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

type receiptFile string

func (path receiptFile) Write(data []byte) (int, error) {
	if err := os.WriteFile(string(path), data, 0600); err != nil {
		return 0, err
	}
	return len(data), nil
}

func readDispatch(input io.Reader) (provider.SubmitRequest, error) {
	data, err := io.ReadAll(io.LimitReader(input, provider.MaxDispatchEnvelopeBytes+1))
	if err != nil || len(data) > provider.MaxDispatchEnvelopeBytes {
		return provider.SubmitRequest{}, errors.New("cannot read bounded dispatch envelope")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var request provider.SubmitRequest
	if err := decoder.Decode(&request); err != nil {
		return provider.SubmitRequest{}, errors.New("invalid dispatch envelope")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) || request.KnownJob != (provider.JobRef{}) || request.ValidateForDispatch() != nil {
		return provider.SubmitRequest{}, errors.New("invalid dispatch envelope")
	}
	return request, nil
}

func verifyInputs(ctx context.Context, input io.Reader, output io.Writer) error {
	request, err := readDispatch(input)
	if err != nil {
		return err
	}
	store, err := newAttemptStore(ctx, max(execution.MaxTaskSpecBytes, execution.MaxExecutionProfileBytes))
	if err != nil {
		return err
	}
	if _, _, err := execution.LoadAttemptInputs(ctx, store, request); err != nil {
		// Transport and parser errors may contain remote or untrusted content.
		switch {
		case errors.Is(err, os.ErrNotExist):
			return errors.New("attempt artifact is missing")
		case errors.Is(err, artifact.ErrTooLarge), errors.Is(err, artifact.ErrCorrupt),
			errors.Is(err, provider.ErrInvalidSubmission), errors.Is(err, execution.ErrInvalidTaskSpec), errors.Is(err, execution.ErrInvalidExecutionProfile):
			return errors.New("attempt artifact verification failed")
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return errors.New("attempt artifact retrieval interrupted")
		default:
			return errors.New("attempt artifact retrieval failed")
		}
	}
	if err := json.NewEncoder(output).Encode(request.ExpectedInputReceipt()); err != nil {
		return errors.New("cannot write input verification receipt")
	}
	return nil
}

func newAttemptStore(ctx context.Context, maxBytes int64) (*artifact.S3Store, error) {
	endpoint, err := url.Parse(os.Getenv("ATG_WORKER_S3_ENDPOINT"))
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.ForceQuery || endpoint.RawQuery != "" || endpoint.Fragment != "" ||
		(endpoint.EscapedPath() != "" && endpoint.EscapedPath() != "/") ||
		(endpoint.Scheme != "https" && !(endpoint.Scheme == "http" && net.ParseIP(endpoint.Hostname()).IsLoopback())) {
		return nil, errors.New("configure ATG_WORKER_S3_ENDPOINT with a credential-free HTTPS origin (HTTP only on loopback)")
	}
	cfg, err := config.LoadDefaultConfig(ctx, config.WithEC2IMDSClientEnableState(imds.ClientDisabled))
	if err != nil || cfg.Region == "" {
		return nil, errors.New("cannot load worker AWS configuration and region")
	}
	client := s3.NewFromConfig(cfg, func(options *s3.Options) {
		options.BaseEndpoint = aws.String(endpoint.String())
		options.UsePathStyle = true
	})
	return artifact.NewS3Store(client, os.Getenv("ATG_WORKER_S3_BUCKET"), maxBytes)
}
