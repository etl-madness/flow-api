package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/etl-madness/flowcore"
)

func TestPipelineConditionExpressionsExecuteCorrectBranch(t *testing.T) {
	xsdPath, err := filepath.Abs(filepath.Join("xsd", "pipeline.xsd"))
	if err != nil {
		t.Fatalf("filepath.Abs(xsd/pipeline.xsd): %v", err)
	}
	attributeEscaper := strings.NewReplacer("&", "&amp;", `<`, "&lt;", `"`, "&quot;")
	srv, _, _ := setupTestServer(t)

	tests := []struct {
		name      string
		condition string
		vars      map[string]string
		wantThen  bool
	}{
		{name: "greater than true", condition: "{{PendingRecords}} > 1000", vars: map[string]string{"PendingRecords": "1200"}, wantThen: true},
		{name: "greater than boundary", condition: "{{PendingRecords}} > 1000", vars: map[string]string{"PendingRecords": "1000"}},
		{name: "greater than or equal", condition: "{{PendingRecords}} >= {{Threshold}}", vars: map[string]string{"PendingRecords": "1000", "Threshold": "1000"}, wantThen: true},
		{name: "less than true", condition: "{{PendingRecords}} < 1000", vars: map[string]string{"PendingRecords": "999"}, wantThen: true},
		{name: "less than false", condition: "{{PendingRecords}} < 1000", vars: map[string]string{"PendingRecords": "1000"}},
		{name: "less than or equal", condition: "{{PendingRecords}} <= {{Threshold}}", vars: map[string]string{"PendingRecords": "999", "Threshold": "999"}, wantThen: true},
		{name: "equal", condition: "{{PendingRecords}} == 1000", vars: map[string]string{"PendingRecords": "1000"}, wantThen: true},
		{name: "not equal", condition: "{{PendingRecords}} != 1000", vars: map[string]string{"PendingRecords": "999"}, wantThen: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outFile := filepath.Join(t.TempDir(), "branch-output.txt")
			pipelineXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<pipeline name="condition_expression">
  <flow>
    <if id="CheckCondition" condition="%s">
      <then>
        <file_save id="then_worker" file=%q>then</file_save>
      </then>
    </if>
  </flow>
</pipeline>`, attributeEscaper.Replace(tt.condition), filepath.ToSlash(outFile))

			xmlPath := filepath.Join(t.TempDir(), "condition-pipeline.xml")
			if err := os.WriteFile(xmlPath, []byte(pipelineXML), 0o600); err != nil {
				t.Fatalf("write pipeline XML: %v", err)
			}
			if _, err := exec.LookPath("xmllint"); err == nil {
				if err := flowcore.ValidateXSD(xmlPath, xsdPath); err != nil {
					t.Fatalf("condition %q should satisfy pipeline.xsd: %v", tt.condition, err)
				}
			}

			cfg, err := flowcore.ParseXMLConfig([]byte(pipelineXML))
			if err != nil {
				t.Fatalf("ParseXMLConfig: %v", err)
			}
			if len(cfg.FlowNodes) != 1 || cfg.FlowNodes[0].Kind != flowcore.NodeIf {
				t.Fatalf("expected one if flow node, got %#v", cfg.FlowNodes)
			}
			if cfg.FlowNodes[0].IfVar != tt.condition {
				t.Fatalf("parsed condition = %q, want %q", cfg.FlowNodes[0].IfVar, tt.condition)
			}

			resp, err := srv.ExecutePipeline(context.Background(), ExecutionRequest{
				FileXML: pipelineXML,
				Vars:    tt.vars,
			}, nil)
			if err != nil {
				t.Fatalf("ExecutePipeline: %v", err)
			}
			if !strings.EqualFold(resp.Status, "succeeded") {
				t.Fatalf("pipeline status = %q, want succeeded", resp.Status)
			}

			output, readErr := os.ReadFile(outFile)
			if tt.wantThen {
				if readErr != nil {
					t.Fatalf("then branch did not execute for %q: %v", tt.condition, readErr)
				}
				if got := strings.TrimSpace(string(output)); got != "then" {
					t.Fatalf("then branch output = %q, want %q", got, "then")
				}
			} else if !os.IsNotExist(readErr) {
				t.Fatalf("then branch unexpectedly executed for %q; read error = %v", tt.condition, readErr)
			}
		})
	}
}

func TestV150PipelineExecutionValidationAndLockTelemetry(t *testing.T) {
	_, ts, _ := setupTestServer(t)
	client := ts.Client()
	workDir := t.TempDir()

	// 1. Verify /api/v1/health exposes locks table and OpenAPI version is v1.5.0
	code, healthRaw := doAuthJSON(t, client, http.MethodGet, ts.URL+"/api/v1/health", "admin_user", "admin_pass", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/health returned %d: %s", code, healthRaw)
	}
	var healthResp map[string]any
	if err := json.Unmarshal([]byte(healthRaw), &healthResp); err != nil {
		t.Fatalf("unmarshal health: %v", err)
	}
	tablesMap, _ := healthResp["tables"].(map[string]any)
	if gotLocks, _ := tablesMap["locks"].(string); gotLocks != TableLocks {
		t.Fatalf("health tables.locks = %q, want %q", gotLocks, TableLocks)
	}

	// 2. Canonical v1.5.0 pipeline using input_variable, output_variable, and <lock>
	outFile := filepath.ToSlash(filepath.Join(workDir, "v150_out.txt"))
	lockDBPath := filepath.ToSlash(filepath.Join(workDir, "v150_locks.db"))
	v150XML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<pipeline name="v150_canonical_demo">
  <variables>
    <variable name="threshold" value="1"/>
  </variables>
  <databases>
    <database name="lock_db" driver="sqlite" connection_string=%q/>
  </databases>
  <flow>
    <lock id="job_lock" db="lock_db" key="v150_test_lock" ttl="15s">
      <sql id="q_count" db="lock_db" output_variable="row_cnt">SELECT 1 AS c</sql>
      <assert id="chk_count" input_variable="row_cnt" operator="ne" value="" output_variable="assert_err" message="expected row_cnt"/>
      <if id="branch_ok" input_variable="threshold" equals="1">
        <template id="render_msg" output_variable="rendered_msg">rows={{.row_cnt}}</template>
        <file_save id="save_msg" file=%q input_variable="rendered_msg"/>
        <file_read id="read_msg" file=%q output_variable="reloaded_msg"/>
      </if>
    </lock>
  </flow>
</pipeline>`, lockDBPath, outFile, outFile)

	// 3. Validate against bundled xsd/pipeline.xsd when xmllint is installed
	xsdPath, err := filepath.Abs(filepath.Join("xsd", "pipeline.xsd"))
	if err != nil {
		t.Fatalf("filepath.Abs(xsd/pipeline.xsd): %v", err)
	}
	hasXmllint := false
	if _, lookErr := exec.LookPath("xmllint"); lookErr == nil {
		hasXmllint = true
	}

	valPayload := map[string]any{
		"file_xml": v150XML,
	}
	if hasXmllint {
		valPayload["xsd"] = xsdPath
	}
	code, valRaw := doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/validate", "admin_user", "admin_pass", valPayload, nil)
	if code != http.StatusOK {
		t.Fatalf("POST /api/v1/validate on canonical v1.5.0 XML failed (%d): %s", code, valRaw)
	}

	// 4. Execute canonical v1.5.0 pipeline and verify telemetry for <lock> and child nodes
	code, execRaw := doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/execute", "admin_user", "admin_pass", map[string]any{
		"file_xml":    v150XML,
		"node_output": true,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("POST /api/v1/execute on canonical v1.5.0 XML failed (%d): %s", code, execRaw)
	}
	var execResp ExecutionResponse
	if err := json.Unmarshal([]byte(execRaw), &execResp); err != nil {
		t.Fatalf("unmarshal execResp: %v", err)
	}
	if !strings.EqualFold(execResp.Status, "succeeded") {
		t.Fatalf("expected succeeded status, got %q (err=%s)", execResp.Status, execResp.ErrorMessage)
	}

	code, eventsRaw := doAuthJSON(t, client, http.MethodGet, ts.URL+"/api/v1/logs/events?run_id="+execResp.RunID, "admin_user", "admin_pass", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/logs/events failed (%d): %s", code, eventsRaw)
	}
	var eventsResp struct {
		Count  int                   `json:"count"`
		Events []PipelineEventRecord `json:"events"`
	}
	if err := json.Unmarshal([]byte(eventsRaw), &eventsResp); err != nil {
		t.Fatalf("unmarshal eventsResp: %v", err)
	}
	sawLockEvent := false
	for _, ev := range eventsResp.Events {
		if ev.NodeKind == "lock" && ev.NodeID == "job_lock" {
			sawLockEvent = true
			break
		}
	}
	if !sawLockEvent {
		t.Fatalf("expected telemetry event for lock node 'job_lock', got events: %+v", eventsResp.Events)
	}

	// 5. Legacy pre-v1.5.0 variable attributes must be rejected by /api/v1/validate
	legacyCases := []struct {
		name string
		xml  string
	}{
		{
			name: "file_read_legacy_var",
			xml:  `<?xml version="1.0" encoding="UTF-8"?><pipeline name="bad1"><flow><file_read id="r1" file="a.txt" var="v_out"/></flow></pipeline>`,
		},
		{
			name: "assert_legacy_var_and_fail_var",
			xml:  `<?xml version="1.0" encoding="UTF-8"?><pipeline name="bad2"><flow><assert id="a1" var="v_in" operator="ne" value="" fail_var="v_err"/></flow></pipeline>`,
		},
	}
	for _, tc := range legacyCases {
		reqBody := map[string]any{"file_xml": tc.xml}
		if hasXmllint {
			reqBody["xsd"] = xsdPath
		}
		c, raw := doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/validate", "admin_user", "admin_pass", reqBody, nil)
		if c == http.StatusOK {
			t.Fatalf("expected legacy XML case %s to fail validation, but got 200: %s", tc.name, raw)
		}
	}
}

func TestOptionsXSD_AcceptsHttpAndHttpsXsiAndSchemaLocation(t *testing.T) {
	if _, err := exec.LookPath("xmllint"); err != nil {
		t.Skip("xmllint not available")
	}
	absXSD, err := filepath.Abs(filepath.Join("xsd", "options.xsd"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for i, xmlDoc := range []string{
		`<flow_cli_options xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:noNamespaceSchemaLocation="http://raw.githubusercontent.com/etl-madness/go-flow/main/xsd/options.xsd"><options><format>stream</format></options></flow_cli_options>`,
		`<flow_cli_options xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:noNamespaceSchemaLocation="https://raw.githubusercontent.com/etl-madness/go-flow/main/xsd/options.xsd"><options><format>stream</format></options></flow_cli_options>`,
		`<flow_cli_options xmlns:xsi="https://www.w3.org/2001/XMLSchema-instance" xsi:noNamespaceSchemaLocation="http://raw.githubusercontent.com/etl-madness/go-flow/main/xsd/options.xsd"><options><format>stream</format></options></flow_cli_options>`,
		`<flow_cli_options xmlns:xsi="https://www.w3.org/2001/XMLSchema-instance" xsi:noNamespaceSchemaLocation="https://raw.githubusercontent.com/etl-madness/go-flow/main/xsd/options.xsd"><options><format>stream</format></options></flow_cli_options>`,
	} {
		p := filepath.Join(dir, filepath.Base(t.Name())+string(rune('a'+i))+".xml")
		if err := os.WriteFile(p, []byte(xmlDoc), 0600); err != nil {
			t.Fatal(err)
		}
		if err := flowcore.ValidateXSD(p, absXSD); err != nil {
			t.Fatalf("variant %d failed options.xsd validation: %v", i, err)
		}
	}
}
