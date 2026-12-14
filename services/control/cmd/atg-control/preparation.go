package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider/kubejob"
)

func renderPreparationJob(input io.Reader, output io.Writer, getenv func(string) string) error {
	data, err := io.ReadAll(io.LimitReader(input, provider.MaxDispatchEnvelopeBytes+1))
	if err != nil || len(data) > provider.MaxDispatchEnvelopeBytes {
		return errors.New("cannot read bounded dispatch envelope")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var request provider.SubmitRequest
	if decoder.Decode(&request) != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		return errors.New("invalid dispatch envelope")
	}
	if getenv("ATG_PREPARE_CREDENTIALS_SECRET") == "" {
		return errors.New("workspace preparation requires a namespace-local read-only S3 credential Secret")
	}
	job, err := kubejob.PreparationJob(kubejob.Config{
		Image: getenv("ATG_PREPARE_IMAGE"), ServiceAccount: getenv("ATG_PREPARE_SERVICE_ACCOUNT"),
		Endpoint: getenv("ATG_WORKER_S3_ENDPOINT"), Bucket: getenv("ATG_WORKER_S3_BUCKET"), Region: getenv("AWS_REGION"),
		CredentialsSecret: getenv("ATG_PREPARE_CREDENTIALS_SECRET"), CAConfigMap: getenv("ATG_PREPARE_CA_CONFIGMAP"),
		RequiredSCC: getenv("ATG_PREPARE_REQUIRED_SCC"),
	}, request, getenv("ATG_EXECUTION_IMAGE"), getenv("ATG_PREPARE_WORKSPACE_CLAIM"))
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(job)
}
