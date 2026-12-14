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
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stopRead := context.AfterFunc(ctx, func() { _ = input.Close() })
	defer stopRead()
	output := io.Writer(os.Stdout)
	if *receiptPath != "" {
		output = receiptFile(*receiptPath)
	}
	if err := verifyInputs(ctx, input, output); err != nil {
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

func verifyInputs(ctx context.Context, input io.Reader, output io.Writer) error {
	data, err := io.ReadAll(io.LimitReader(input, provider.MaxDispatchEnvelopeBytes+1))
	if err != nil || len(data) > provider.MaxDispatchEnvelopeBytes {
		return errors.New("cannot read bounded dispatch envelope")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var request provider.SubmitRequest
	if err := decoder.Decode(&request); err != nil {
		return errors.New("invalid dispatch envelope")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) || request.KnownJob != (provider.JobRef{}) || request.ValidateForDispatch() != nil {
		return errors.New("invalid dispatch envelope")
	}
	store, err := newAttemptStore(ctx)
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

func newAttemptStore(ctx context.Context) (*artifact.S3Store, error) {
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
	return artifact.NewS3Store(client, os.Getenv("ATG_WORKER_S3_BUCKET"), max(execution.MaxTaskSpecBytes, execution.MaxExecutionProfileBytes))
}
