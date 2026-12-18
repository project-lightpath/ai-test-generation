package main

import (
	"strings"
	"testing"
)

func TestLoadProductionConfigRequiresPinnedCatalogAndRestrictedEgressInputs(t *testing.T) {
	values := map[string]string{
		"ATG_DATABASE_URL":                       "postgres://atg:secret@postgres.atg.svc/atg?sslmode=verify-full",
		"ATG_S3_ENDPOINT":                        "https://rgw.example.org",
		"ATG_S3_BUCKET":                          "atg-artifacts",
		"ATG_AWS_REGION":                         "us-east-1",
		"ATG_NAMESPACE":                          "atg-standalone",
		"ATG_EXECUTION_CATALOG_FILE":             "/etc/atg/catalog.json",
		"ATG_EXECUTION_CATALOG_SHA256":           "sha256:" + strings.Repeat("a", 64),
		"ATG_WORKER_INPUTS_IMAGE":                "quay.io/example/inputs@sha256:" + strings.Repeat("b", 64),
		"ATG_WORKER_INPUTS_SERVICE_ACCOUNT":      "atg-inputs",
		"ATG_WORKER_PREPARATION_IMAGE":           "quay.io/example/prepare@sha256:" + strings.Repeat("1", 64),
		"ATG_WORKER_PREPARATION_SERVICE_ACCOUNT": "atg-prepare",
		"ATG_WORKER_EXECUTION_IMAGE":             "quay.io/example/maven@sha256:" + strings.Repeat("c", 64),
		"ATG_WORKER_EXECUTION_SERVICE_ACCOUNT":   "atg-maven",
		"ATG_REPORT_READER_IMAGE":                "quay.io/example/reader@sha256:" + strings.Repeat("d", 64),
		"ATG_REPORT_READER_SERVICE_ACCOUNT":      "atg-reader",
		"ATG_WORKER_S3_CREDENTIALS_SECRET":       "atg-s3-credentials",
		"ATG_WORKER_S3_CA_CONFIGMAP":             "atg-s3-ca",
		"ATG_EXECUTION_STORAGE_CLASS":            "ocs-storagecluster-ceph-rbd",
		"ATG_WORKSPACE_PVC_SIZE":                 "4Gi",
		"ATG_RESULTS_PVC_SIZE":                   "2Gi",
		"ATG_REQUIRED_SCC":                       "restricted-v2",
		"ATG_API_AUDIENCE":                       "atg-api",
		"ATG_AUTHORIZATION_REF":                  "atg-execution-rbac-v1",
		"ATG_PROVIDER_ID":                        "ocp-edge94",
		"ATG_CONTROLLER_ID":                      "atg-control-0",
		"ATG_ENVIRONMENT_KIND":                   "openshift",
		"ATG_ENVIRONMENT_ID":                     "ocp-edge94",
		"ATG_ENVIRONMENT_VERSION":                "4.18",
		"ATG_ENVIRONMENT_SHA256":                 "sha256:" + strings.Repeat("e", 64),
		"ATG_PREPARATION_EGRESS_RULES_JSON":      `[{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"openshift-dns"}}}],"ports":[{"protocol":"UDP","port":53},{"protocol":"TCP","port":53}]},{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"openshift-storage"}}}],"ports":[{"protocol":"TCP","port":443}]},{"to":[{"ipBlock":{"cidr":"20.217.135.5/32"}}],"ports":[{"protocol":"TCP","port":443}]}]`,
	}
	getenv := func(key string) string { return values[key] }
	config, err := loadProductionConfig(getenv)
	if err != nil {
		t.Fatalf("load valid production config: %v", err)
	}
	if config.claimLease <= config.pollInterval || len(config.egress) != 3 || config.environment.ID != "ocp-edge94" {
		t.Fatalf("production config was not fully resolved: %#v", config)
	}
	values["ATG_EXECUTION_CATALOG_ALLOW_EMPTY"] = "true"
	config, err = loadProductionConfig(getenv)
	if err != nil || !config.allowEmptyCatalog {
		t.Fatalf("explicit empty catalog lab mode = %#v, %v", config, err)
	}
	values["ATG_EXECUTION_CATALOG_ALLOW_EMPTY"] = "yes"
	if _, err := loadProductionConfig(getenv); err == nil {
		t.Fatal("production config accepted an ambiguous empty-catalog setting")
	}
	values["ATG_EXECUTION_CATALOG_ALLOW_EMPTY"] = "false"
	delete(values, "ATG_EXECUTION_CATALOG_SHA256")
	if _, err := loadProductionConfig(getenv); err == nil {
		t.Fatal("production mode accepted an unpinned execution catalog")
	}
	values["ATG_EXECUTION_CATALOG_SHA256"] = "sha256:" + strings.Repeat("a", 64)
	values["ATG_PREPARATION_EGRESS_RULES_JSON"] = `[{"to":[{"ipBlock":{"cidr":"0.0.0.0/0"}}],"ports":[{"protocol":"TCP","port":443}]}]`
	if _, err := loadProductionConfig(getenv); err == nil {
		t.Fatal("production mode accepted unrestricted preparation egress")
	}
	values["ATG_PREPARATION_EGRESS_RULES_JSON"] = `[{"to":[{"ipBlock":{"cidr":"198.51.100.0/24"}}],"ports":[{"protocol":"TCP","port":443}]}]`
	values["ATG_DATABASE_URL"] = "postgres://atg:secret@postgres.atg.svc/atg?sslmode=disable"
	if _, err := loadProductionConfig(getenv); err == nil {
		t.Fatal("production mode accepted a PostgreSQL URL without hostname verification")
	}
}

func TestProductionEgressAndRoleConfigurationRejectMalformedDocuments(t *testing.T) {
	for _, raw := range []string{"", "[]", `[{"unknown":true}]`, `[{"to":[]} ] trailing`} {
		if _, err := decodeProductionEgress(raw); err == nil {
			t.Errorf("decodeProductionEgress(%q) succeeded", raw)
		}
	}
	for _, raw := range []string{`null`, `[]`, `{"team":"role"} {"extra":"value"}`} {
		if _, err := decodeRoleGroups(raw); err == nil {
			t.Errorf("decodeRoleGroups(%q) succeeded", raw)
		}
	}
}
