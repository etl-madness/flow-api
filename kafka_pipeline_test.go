package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/etl-madness/flowcore"
	"github.com/twmb/franz-go/pkg/kmsg"
)

type storedKafkaBatch struct {
	baseOffset int64
	nextOffset int64
	raw        []byte
}

type mockKafkaBroker struct {
	ln          net.Listener
	host        string
	port        int32
	mu          sync.Mutex
	topics      map[string][]storedKafkaBatch
	offsets     map[string]map[string]int64 // group -> topic -> committed offset
	generations map[string]int32
	assignments map[string][]byte
	closed      chan struct{}
}

func startMockKafkaBroker(t *testing.T) *mockKafkaBroker {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock kafka broker: %v", err)
	}
	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		t.Fatalf("split host port: %v", err)
	}
	port, _ := strconv.Atoi(portStr)
	b := &mockKafkaBroker{
		ln:          ln,
		host:        host,
		port:        int32(port),
		topics:      make(map[string][]storedKafkaBatch),
		offsets:     make(map[string]map[string]int64),
		generations: make(map[string]int32),
		assignments: make(map[string][]byte),
		closed:      make(chan struct{}),
	}
	go b.acceptLoop()
	t.Cleanup(func() {
		close(b.closed)
		_ = ln.Close()
	})
	return b
}

func (b *mockKafkaBroker) Addr() string {
	return b.ln.Addr().String()
}

func (b *mockKafkaBroker) acceptLoop() {
	for {
		conn, err := b.ln.Accept()
		if err != nil {
			select {
			case <-b.closed:
				return
			default:
				continue
			}
		}
		go b.handleConn(conn)
	}
}

func readUvarintSlice(src []byte) (uint64, []byte, bool) {
	v, n := binary.Uvarint(src)
	if n <= 0 {
		return 0, nil, false
	}
	return v, src[n:], true
}

func skipRequestHeaderTags(src []byte) ([]byte, bool) {
	numTags, rest, ok := readUvarintSlice(src)
	if !ok {
		return nil, false
	}
	for i := uint64(0); i < numTags; i++ {
		_, rest, ok = readUvarintSlice(rest)
		if !ok {
			return nil, false
		}
		tagLen, afterLen, ok := readUvarintSlice(rest)
		if !ok || uint64(len(afterLen)) < tagLen {
			return nil, false
		}
		rest = afterLen[tagLen:]
	}
	return rest, true
}

func parseKafkaRequestHeader(frame []byte, flexible bool) (int32, []byte, bool) {
	if len(frame) < 10 {
		return 0, nil, false
	}
	corrID := int32(binary.BigEndian.Uint32(frame[4:8]))
	clientLen := int(int16(binary.BigEndian.Uint16(frame[8:10])))
	pos := 10
	if clientLen >= 0 {
		if len(frame) < pos+clientLen {
			return 0, nil, false
		}
		pos += clientLen
	}
	body := frame[pos:]
	if flexible {
		var ok bool
		body, ok = skipRequestHeaderTags(body)
		if !ok {
			return 0, nil, false
		}
	}
	return corrID, body, true
}

func (b *mockKafkaBroker) handleConn(conn net.Conn) {
	defer conn.Close()
	var sizeBuf [4]byte
	for {
		if _, err := io.ReadFull(conn, sizeBuf[:]); err != nil {
			return
		}
		frameLen := binary.BigEndian.Uint32(sizeBuf[:])
		if frameLen < 8 || frameLen > 64<<20 {
			return
		}
		frame := make([]byte, frameLen)
		if _, err := io.ReadFull(conn, frame); err != nil {
			return
		}
		apiKey := int16(binary.BigEndian.Uint16(frame[0:2]))
		apiVer := int16(binary.BigEndian.Uint16(frame[2:4]))

		req := kmsg.RequestForKey(apiKey)
		if req == nil {
			return
		}
		req.SetVersion(apiVer)
		// Kafka RequestHeader is flexible when req.IsFlexible(), except ControlledShutdown v0 (unused here).
		corrID, body, ok := parseKafkaRequestHeader(frame, req.IsFlexible())
		if !ok {
			return
		}
		if err := req.ReadFrom(body); err != nil {
			return
		}

		resp := b.dispatch(req)
		if resp == nil {
			return
		}
		if fetchReq, ok := req.(*kmsg.FetchRequest); ok && fetchReq.MaxWaitMillis > 0 {
			if fetchResp, ok := resp.(*kmsg.FetchResponse); ok {
				hasRecords := false
				for _, t := range fetchResp.Topics {
					for _, p := range t.Partitions {
						if len(p.RecordBatches) > 0 || p.ErrorCode != 0 {
							hasRecords = true
							break
						}
					}
				}
				if !hasRecords {
					time.Sleep(10 * time.Millisecond)
				}
			}
		}

		var payload []byte
		payload = binary.BigEndian.AppendUint32(payload, uint32(corrID))
		// ApiVersionsResponse (key 18) always uses v0 response header (no header tag buffer).
		if resp.IsFlexible() && resp.Key() != 18 {
			payload = append(payload, 0)
		}
		payload = resp.AppendTo(payload)

		out := make([]byte, 4+len(payload))
		binary.BigEndian.PutUint32(out[0:4], uint32(len(payload)))
		copy(out[4:], payload)
		if _, err := conn.Write(out); err != nil {
			return
		}
	}
}

func (b *mockKafkaBroker) highWatermarkLocked(topic string) int64 {
	batches := b.topics[topic]
	if len(batches) == 0 {
		return 0
	}
	return batches[len(batches)-1].nextOffset
}

func (b *mockKafkaBroker) dispatch(req kmsg.Request) kmsg.Response {
	b.mu.Lock()
	defer b.mu.Unlock()

	switch r := req.(type) {
	case *kmsg.ApiVersionsRequest:
		resp := kmsg.NewPtrApiVersionsResponse()
		resp.SetVersion(r.GetVersion())
		// Advertise non-flexible versions so every subsequent request/response uses simple headers.
		supported := []struct {
			key int16
			max int16
		}{
			{0, 7},               // Produce
			{1, 11},              // Fetch
			{2, 5},               // ListOffsets
			{3, 7},               // Metadata
			{8, 6},               // OffsetCommit
			{9, 5},               // OffsetFetch
			{10, 2},              // FindCoordinator
			{11, 5},              // JoinGroup
			{12, 3},              // Heartbeat
			{13, 2},              // LeaveGroup
			{14, 3},              // SyncGroup
			{18, r.MaxVersion()}, // ApiVersions
			{22, 1},              // InitProducerID
		}
		for _, s := range supported {
			k := kmsg.NewApiVersionsResponseApiKey()
			k.ApiKey = s.key
			k.MinVersion = 0
			k.MaxVersion = s.max
			resp.ApiKeys = append(resp.ApiKeys, k)
		}
		return resp

	case *kmsg.MetadataRequest:
		resp := kmsg.NewPtrMetadataResponse()
		resp.SetVersion(r.GetVersion())
		clusterID := "mock-flowapi-cluster"
		resp.ClusterID = &clusterID
		resp.ControllerID = 1
		brk := kmsg.NewMetadataResponseBroker()
		brk.NodeID = 1
		brk.Host = b.host
		brk.Port = b.port
		resp.Brokers = []kmsg.MetadataResponseBroker{brk}

		var topicNames []string
		if r.Topics == nil {
			for name := range b.topics {
				topicNames = append(topicNames, name)
			}
		} else {
			for _, rt := range r.Topics {
				name := ""
				if rt.Topic != nil {
					name = *rt.Topic
				}
				if name != "" {
					if _, ok := b.topics[name]; !ok {
						b.topics[name] = nil
					}
					topicNames = append(topicNames, name)
				}
			}
		}
		for _, name := range topicNames {
			n := name
			mt := kmsg.NewMetadataResponseTopic()
			mt.Topic = &n
			mp := kmsg.NewMetadataResponseTopicPartition()
			mp.Partition = 0
			mp.Leader = 1
			mp.LeaderEpoch = 0
			mp.Replicas = []int32{1}
			mp.ISR = []int32{1}
			mt.Partitions = []kmsg.MetadataResponseTopicPartition{mp}
			resp.Topics = append(resp.Topics, mt)
		}
		return resp

	case *kmsg.InitProducerIDRequest:
		resp := kmsg.NewPtrInitProducerIDResponse()
		resp.SetVersion(r.GetVersion())
		resp.ProducerID = 1001
		resp.ProducerEpoch = 0
		return resp

	case *kmsg.ProduceRequest:
		resp := kmsg.NewPtrProduceResponse()
		resp.SetVersion(r.GetVersion())
		for _, rt := range r.Topics {
			pt := kmsg.NewProduceResponseTopic()
			pt.Topic = rt.Topic
			for _, rp := range rt.Partitions {
				pp := kmsg.NewProduceResponseTopicPartition()
				pp.Partition = rp.Partition
				pp.LogAppendTime = -1
				pp.LogStartOffset = 0

				var batch kmsg.RecordBatch
				if err := batch.ReadFrom(rp.Records); err != nil {
					pp.ErrorCode = 2 // CORRUPT_MESSAGE
				} else {
					base := b.highWatermarkLocked(rt.Topic)
					rawCopy := make([]byte, len(rp.Records))
					copy(rawCopy, rp.Records)
					binary.BigEndian.PutUint64(rawCopy[0:8], uint64(base))
					b.topics[rt.Topic] = append(b.topics[rt.Topic], storedKafkaBatch{
						baseOffset: base,
						nextOffset: base + int64(batch.NumRecords),
						raw:        rawCopy,
					})
					pp.BaseOffset = base
				}
				pt.Partitions = append(pt.Partitions, pp)
			}
			resp.Topics = append(resp.Topics, pt)
		}
		return resp

	case *kmsg.FindCoordinatorRequest:
		resp := kmsg.NewPtrFindCoordinatorResponse()
		resp.SetVersion(r.GetVersion())
		resp.NodeID = 1
		resp.Host = b.host
		resp.Port = b.port
		return resp

	case *kmsg.JoinGroupRequest:
		resp := kmsg.NewPtrJoinGroupResponse()
		resp.SetVersion(r.GetVersion())
		memberID := r.MemberID
		if memberID == "" {
			memberID = fmt.Sprintf("member-%s-1", r.Group)
			if r.GetVersion() >= 4 {
				resp.ErrorCode = 79 // MEMBER_ID_REQUIRED
				resp.Generation = -1
				resp.MemberID = memberID
				return resp
			}
		}
		b.generations[r.Group]++
		gen := b.generations[r.Group]
		proto := "cooperative-sticky"
		var meta []byte
		if len(r.Protocols) > 0 {
			proto = r.Protocols[0].Name
			meta = r.Protocols[0].Metadata
		}
		resp.Generation = gen
		resp.Protocol = &proto
		resp.LeaderID = memberID
		resp.MemberID = memberID
		m := kmsg.NewJoinGroupResponseMember()
		m.MemberID = memberID
		m.ProtocolMetadata = meta
		resp.Members = []kmsg.JoinGroupResponseMember{m}
		return resp

	case *kmsg.SyncGroupRequest:
		resp := kmsg.NewPtrSyncGroupResponse()
		resp.SetVersion(r.GetVersion())
		for _, ga := range r.GroupAssignment {
			if ga.MemberID == r.MemberID {
				b.assignments[r.Group] = ga.MemberAssignment
			}
		}
		resp.MemberAssignment = b.assignments[r.Group]
		return resp

	case *kmsg.HeartbeatRequest:
		resp := kmsg.NewPtrHeartbeatResponse()
		resp.SetVersion(r.GetVersion())
		return resp

	case *kmsg.LeaveGroupRequest:
		resp := kmsg.NewPtrLeaveGroupResponse()
		resp.SetVersion(r.GetVersion())
		return resp

	case *kmsg.OffsetFetchRequest:
		resp := kmsg.NewPtrOffsetFetchResponse()
		resp.SetVersion(r.GetVersion())
		grpMap := b.offsets[r.Group]
		for _, rt := range r.Topics {
			ot := kmsg.NewOffsetFetchResponseTopic()
			ot.Topic = rt.Topic
			for _, part := range rt.Partitions {
				op := kmsg.NewOffsetFetchResponseTopicPartition()
				op.Partition = part
				op.LeaderEpoch = -1
				if grpMap != nil {
					if off, ok := grpMap[rt.Topic]; ok {
						op.Offset = off
					} else {
						op.Offset = -1
					}
				} else {
					op.Offset = -1
				}
				ot.Partitions = append(ot.Partitions, op)
			}
			resp.Topics = append(resp.Topics, ot)
		}
		return resp

	case *kmsg.OffsetCommitRequest:
		resp := kmsg.NewPtrOffsetCommitResponse()
		resp.SetVersion(r.GetVersion())
		if b.offsets[r.Group] == nil {
			b.offsets[r.Group] = make(map[string]int64)
		}
		for _, rt := range r.Topics {
			ct := kmsg.NewOffsetCommitResponseTopic()
			ct.Topic = rt.Topic
			for _, rp := range rt.Partitions {
				b.offsets[r.Group][rt.Topic] = rp.Offset
				cp := kmsg.NewOffsetCommitResponseTopicPartition()
				cp.Partition = rp.Partition
				ct.Partitions = append(ct.Partitions, cp)
			}
			resp.Topics = append(resp.Topics, ct)
		}
		return resp

	case *kmsg.ListOffsetsRequest:
		resp := kmsg.NewPtrListOffsetsResponse()
		resp.SetVersion(r.GetVersion())
		for _, rt := range r.Topics {
			lt := kmsg.NewListOffsetsResponseTopic()
			lt.Topic = rt.Topic
			hwm := b.highWatermarkLocked(rt.Topic)
			for _, rp := range rt.Partitions {
				lp := kmsg.NewListOffsetsResponseTopicPartition()
				lp.Partition = rp.Partition
				lp.Timestamp = -1
				lp.LeaderEpoch = 0
				if rp.Timestamp == -2 { // earliest
					lp.Offset = 0
				} else {
					lp.Offset = hwm
				}
				if r.GetVersion() == 0 {
					lp.OldStyleOffsets = []int64{lp.Offset}
				}
				lt.Partitions = append(lt.Partitions, lp)
			}
			resp.Topics = append(resp.Topics, lt)
		}
		return resp

	case *kmsg.FetchRequest:
		resp := kmsg.NewPtrFetchResponse()
		resp.SetVersion(r.GetVersion())
		for _, rt := range r.Topics {
			ft := kmsg.NewFetchResponseTopic()
			ft.Topic = rt.Topic
			hwm := b.highWatermarkLocked(rt.Topic)
			batches := b.topics[rt.Topic]
			for _, rp := range rt.Partitions {
				fp := kmsg.NewFetchResponseTopicPartition()
				fp.Partition = rp.Partition
				fp.HighWatermark = hwm
				fp.LastStableOffset = hwm
				fp.LogStartOffset = 0
				fp.PreferredReadReplica = -1
				if rp.FetchOffset < 0 || rp.FetchOffset > hwm {
					fp.ErrorCode = 1 // OFFSET_OUT_OF_RANGE
				} else {
					for _, sb := range batches {
						if sb.nextOffset > rp.FetchOffset {
							fp.RecordBatches = append(fp.RecordBatches, sb.raw...)
						}
					}
				}
				ft.Partitions = append(ft.Partitions, fp)
			}
			resp.Topics = append(resp.Topics, ft)
		}
		return resp
	}
	return nil
}

func TestKafkaNodeIdentityAndDBTargetRegistration(t *testing.T) {
	if kind, id := nodeIdentityFromAST(flowcore.PipelineNode{
		Kind:  flowcore.NodeKafka,
		Kafka: &flowcore.KafkaElement{ID: "consume_orders"},
	}); kind != "kafka" || id != "consume_orders" {
		t.Fatalf("nodeIdentityFromAST(Kafka) = (%q, %q), want (\"kafka\", \"consume_orders\")", kind, id)
	}
	if kind, id := nodeIdentityFromAST(flowcore.PipelineNode{Kind: flowcore.NodeKafka}); kind != "kafka" || id != "" {
		t.Fatalf("nodeIdentityFromAST(nil Kafka) = (%q, %q), want (\"kafka\", \"\")", kind, id)
	}

	sink := NewDatabaseSink(nil, "sqlite", true, false)
	nodes := []flowcore.PipelineNode{
		{
			Kind:  flowcore.NodeKafka,
			Kafka: &flowcore.KafkaElement{ID: "publish_var", Operation: "write", InputVar: "PAYLOAD"},
		},
		{
			Kind:  flowcore.NodeKafka,
			Kafka: &flowcore.KafkaElement{ID: "publish_db", Operation: "write", DBName: "outbox_db", Query: "SELECT * FROM outbox"},
		},
		{
			Kind:        flowcore.NodeGroup,
			GroupID:     "tx_ingest",
			Transaction: true,
			DBName:      "warehouse_db",
			Children: []flowcore.PipelineNode{
				{
					Kind:  flowcore.NodeKafka,
					Kafka: &flowcore.KafkaElement{ID: "consume_db", Operation: "read", DBName: "warehouse_db", TargetTable: "kafka_events"},
				},
			},
		},
		{
			Kind: flowcore.NodeLock,
			Lock: &flowcore.LockElement{
				ID:     "kafka_lock",
				DBName: "lock_db",
				Children: []flowcore.PipelineNode{
					{
						Kind:  flowcore.NodeKafka,
						Kafka: &flowcore.KafkaElement{ID: "locked_consume", Operation: "read", DBName: "warehouse_db", TargetTable: "kafka_events"},
					},
				},
			},
		},
	}
	sink.RegisterNodes(nodes)

	if _, exists := sink.nodeTargets["publish_var"]; exists {
		t.Fatalf("variable-only <kafka> node should not register a DB target, got %+v", sink.nodeTargets["publish_var"])
	}
	for key, want := range map[string]NodeDBTarget{
		"publish_db":        {NodeKind: "kafka", DBName: "outbox_db"},
		"kafka[1]":          {NodeKind: "kafka", DBName: "outbox_db"},
		"consume_db":        {NodeKind: "kafka", DBName: "warehouse_db"},
		"group[2]/kafka[0]": {NodeKind: "kafka", DBName: "warehouse_db"},
		"locked_consume":    {NodeKind: "kafka", DBName: "warehouse_db"},
		"lock[3]/kafka[0]":  {NodeKind: "kafka", DBName: "warehouse_db"},
	} {
		got, ok := sink.nodeTargets[key]
		if !ok || got != want {
			t.Fatalf("nodeTargets[%q] = (%+v, %v), want (%+v, true)", key, got, ok, want)
		}
	}
}

func TestKafkaValidationXSDAndAST(t *testing.T) {
	_, ts, _ := setupTestServer(t)
	client := ts.Client()

	xsdPath, err := filepath.Abs(filepath.Join("xsd", "pipeline.xsd"))
	if err != nil {
		t.Fatalf("filepath.Abs(xsd/pipeline.xsd): %v", err)
	}
	hasXmllint := false
	if _, lookErr := exec.LookPath("xmllint"); lookErr == nil {
		hasXmllint = true
	}

	validPipeline := `<?xml version="1.0" encoding="UTF-8"?>
<pipeline name="kafka_all_containers_validation">
  <variables>
    <variable name="KAFKA_BROKERS" value="broker1:9092,broker2:9092"/>
    <variable name="BATCH_JSON" value="[]"/>
    <variable name="FLAG" value="1"/>
  </variables>
  <databases>
    <database name="app_db" driver="sqlite" connection_string=":memory:"/>
  </databases>
  <preflight>
    <kafka id="pre_read" operation="read" brokers="{{KAFKA_BROKERS}}" topic="health-events"
           group="preflight-grp" start_offset="latest" idle_timeout="500ms" output_variable="PRE_MSGS" timeout="5s"/>
    <kafka id="pre_peek_direct" operation="read" brokers="{{KAFKA_BROKERS}}" topic="health-events"
           start_offset="earliest" commit_offsets="false" idle_timeout="250ms" output_variable="PRE_PEEK" timeout="5s"/>
  </preflight>
  <flow>
    <kafka id="top_write" operation="write" brokers="{{KAFKA_BROKERS}}" topic="orders"
           input_variable="BATCH_JSON" max_messages="100" max_message_bytes="65536" max_batch_bytes="1048576"
           tls="true" tls_ca_file="certs/ca.pem" tls_cert_file="certs/client.pem" tls_key_file="certs/client.key"
           tls_server_name="kafka.internal" sasl_mechanism="SCRAM-SHA-512"
           sasl_username="{{KAFKA_USER}}" sasl_password="{{KAFKA_PASSWORD}}"/>
    <group id="tx_grp" transaction="true" db="app_db">
      <kafka id="grp_read_db" operation="read" brokers="{{KAFKA_BROKERS}}" topic="orders"
             group="orders-loader" start_offset="earliest" db="app_db" target_table="kafka_events"/>
    </group>
    <if id="if_inline" input_variable="FLAG" equals="1">
      <kafka id="inline_if_write" operation="write" brokers="{{KAFKA_BROKERS}}" topic="audit" input_variable="BATCH_JSON"/>
    </if>
    <if id="if_branches" condition="{{FLAG}} == 1">
      <then>
        <kafka id="then_write_db" operation="write" brokers="{{KAFKA_BROKERS}}" topic="outbox-topic" db="app_db">
          SELECT "key", "value", "headers", "timestamp" FROM kafka_outbox
        </kafka>
      </then>
      <else>
        <kafka id="else_read_var" operation="read" brokers="{{KAFKA_BROKERS}}" topic="fallback"
               group="fallback-grp" output_variable="FALLBACK_MSGS"/>
      </else>
    </if>
    <foreach id="loop_partitions" db="app_db">
      SELECT 'orders' AS topic_name
      <kafka id="foreach_write" operation="write" brokers="{{KAFKA_BROKERS}}" topic="{{topic_name}}" input_variable="BATCH_JSON"/>
    </foreach>
    <lock id="dist_lock" db="app_db" key="kafka_consumer_lock" ttl="30s">
      <kafka id="lock_read" operation="read" brokers="{{KAFKA_BROKERS}}" topic="exclusive"
             group="exclusive-grp" output_variable="EXCLUSIVE_MSGS"/>
    </lock>
  </flow>
</pipeline>`

	valReq := map[string]any{"file_xml": validPipeline}
	if hasXmllint {
		valReq["xsd"] = xsdPath
	}
	code, raw := doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/validate", "admin_user", "admin_pass", valReq, nil)
	if code != http.StatusOK {
		t.Fatalf("POST /api/v1/validate failed on valid <kafka> pipeline (%d): %s", code, raw)
	}

	invalidCases := []struct {
		name string
		xml  string
	}{
		{
			name: "missing_brokers_and_invalid_operation",
			xml:  `<?xml version="1.0" encoding="UTF-8"?><pipeline><flow><kafka id="k1" operation="delete" brokers="" topic="t1"/></flow></pipeline>`,
		},
		{
			name: "read_missing_consumer_group",
			xml:  `<?xml version="1.0" encoding="UTF-8"?><pipeline><flow><kafka id="k2" operation="read" brokers="localhost:9092" topic="t1" output_variable="OUT"/></flow></pipeline>`,
		},
		{
			name: "read_both_output_variable_and_db",
			xml: `<?xml version="1.0" encoding="UTF-8"?><pipeline>
  <databases><database name="d1" driver="sqlite" connection_string=":memory:"/></databases>
  <flow><kafka id="k3" operation="read" brokers="localhost:9092" topic="t1" group="g1" output_variable="OUT" db="d1" target_table="tbl"/></flow>
</pipeline>`,
		},
		{
			name: "write_db_missing_select_query",
			xml: `<?xml version="1.0" encoding="UTF-8"?><pipeline>
  <databases><database name="d1" driver="sqlite" connection_string=":memory:"/></databases>
  <flow><kafka id="k4" operation="write" brokers="localhost:9092" topic="t1" db="d1"/></flow>
</pipeline>`,
		},
		{
			name: "unregistered_database_reference",
			xml:  `<?xml version="1.0" encoding="UTF-8"?><pipeline><flow><kafka id="k5" operation="read" brokers="localhost:9092" topic="t1" group="g1" db="missing_db" target_table="tbl"/></flow></pipeline>`,
		},
		{
			name: "idle_timeout_exceeds_timeout",
			xml:  `<?xml version="1.0" encoding="UTF-8"?><pipeline><flow><kafka id="k6" operation="read" brokers="localhost:9092" topic="t1" group="g1" timeout="1s" idle_timeout="5s" output_variable="OUT"/></flow></pipeline>`,
		},
		{
			name: "write_rejects_commit_offsets_and_idle_timeout",
			xml:  `<?xml version="1.0" encoding="UTF-8"?><pipeline><flow><kafka id="k7" operation="write" brokers="localhost:9092" topic="t1" input_variable="IN" commit_offsets="false" idle_timeout="1s"/></flow></pipeline>`,
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			reqBody := map[string]any{"file_xml": tc.xml}
			if hasXmllint {
				reqBody["xsd"] = xsdPath
			}
			c, respRaw := doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/validate", "admin_user", "admin_pass", reqBody, nil)
			if c == http.StatusOK {
				t.Fatalf("expected invalid <kafka> case %s to be rejected, got 200: %s", tc.name, respRaw)
			}
		})
	}
}

func TestKafkaEndToEndVariableDatabaseAndWorkspaceExecution(t *testing.T) {
	broker := startMockKafkaBroker(t)
	apiSrv, ts, _ := setupTestServer(t)
	client := ts.Client()

	t.Run("variable_roundtrip_artifact_sse_and_telemetry", func(t *testing.T) {
		outFile := filepath.ToSlash(filepath.Join(t.TempDir(), "received_kafka.json"))
		keyB64 := base64.StdEncoding.EncodeToString([]byte("order-42"))
		valB64 := base64.StdEncoding.EncodeToString([]byte("hello from go-flowAPI"))
		hdrB64 := base64.StdEncoding.EncodeToString([]byte("flowapi-test"))
		inputEnvelope := fmt.Sprintf(
			`[{"key":%q,"value":%q,"headers":[{"key":"source","value":%q}]},{"key":null,"value":null}]`,
			keyB64, valB64, hdrB64,
		)

		pipelineXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<pipeline name="kafka_var_roundtrip">
  <variables>
    <variable name="KAFKA_BROKERS" value=%q/>
    <variable name="KAFKA_TOPIC" value="orders-var-topic"/>
    <variable name="KAFKA_GROUP" value="orders-var-group"/>
  </variables>
  <flow>
    <kafka id="pub_var" operation="write"
           brokers="{{KAFKA_BROKERS}}" topic="{{KAFKA_TOPIC}}"
           input_variable="MESSAGES" timeout="5s"/>
    <kafka id="sub_var" operation="read"
           brokers="{{KAFKA_BROKERS}}" topic="{{KAFKA_TOPIC}}"
           group="{{KAFKA_GROUP}}" start_offset="earliest"
           output_variable="RECEIVED_MESSAGES" timeout="5s"/>
    <file_save id="save_received" file=%q input_variable="RECEIVED_MESSAGES"/>
  </flow>
</pipeline>`, broker.Addr(), outFile)

		// Store as a database pipeline artifact via POST /api/v1/artifacts/pipeline
		code, createRaw := doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/artifacts/pipeline", "admin_user", "admin_pass", map[string]any{
			"name":        "kafka_var_roundtrip",
			"description": "Kafka variable round-trip pipeline",
			"content":     pipelineXML,
			"upsert":      true,
		}, nil)
		if code != http.StatusCreated && code != http.StatusOK {
			t.Fatalf("POST /api/v1/artifacts/pipeline failed (%d): %s", code, createRaw)
		}

		// Execute stored pipeline artifact via POST /api/v1/execute with node_output=true
		code, execRaw := doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/execute", "admin_user", "admin_pass", map[string]any{
			"file":        "kafka_var_roundtrip",
			"vars":        map[string]string{"MESSAGES": inputEnvelope},
			"node_output": true,
		}, nil)
		if code != http.StatusOK {
			t.Fatalf("POST /api/v1/execute failed (%d): %s", code, execRaw)
		}
		var execResp ExecutionResponse
		if err := json.Unmarshal(execRaw, &execResp); err != nil {
			t.Fatalf("unmarshal ExecutionResponse: %v", err)
		}
		if !strings.EqualFold(execResp.Status, "succeeded") {
			t.Fatalf("expected succeeded, got %q (error=%s)", execResp.Status, execResp.ErrorMessage)
		}

		// Verify consumed Kafka envelopes including tombstone record (value: null)
		savedBytes, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatalf("read saved Kafka JSON output: %v", err)
		}
		var received []struct {
			Topic     string  `json:"topic"`
			Partition int32   `json:"partition"`
			Offset    int64   `json:"offset"`
			Key       *string `json:"key"`
			Value     *string `json:"value"`
			Headers   []struct {
				Key   string `json:"key"`
				Value string `json:"value"`
			} `json:"headers"`
		}
		if err := json.Unmarshal(savedBytes, &received); err != nil {
			t.Fatalf("unmarshal received messages (%s): %v", string(savedBytes), err)
		}
		if len(received) != 2 {
			t.Fatalf("expected 2 Kafka messages, got %d: %s", len(received), string(savedBytes))
		}
		if received[0].Key == nil || *received[0].Key != keyB64 || received[0].Value == nil || *received[0].Value != valB64 {
			t.Fatalf("unexpected first Kafka message: %+v", received[0])
		}
		if len(received[0].Headers) != 1 || received[0].Headers[0].Key != "source" || received[0].Headers[0].Value != hdrB64 {
			t.Fatalf("unexpected Kafka headers: %+v", received[0].Headers)
		}
		if received[1].Value != nil {
			t.Fatalf("expected second Kafka message to be tombstone (null value), got %v", *received[1].Value)
		}

		// Verify telemetry events and node_output in /api/v1/logs/events
		code, evRaw := doAuthJSON(t, client, http.MethodGet, ts.URL+"/api/v1/logs/events?run_id="+execResp.RunID, "admin_user", "admin_pass", nil, nil)
		if code != http.StatusOK {
			t.Fatalf("GET /api/v1/logs/events failed (%d): %s", code, evRaw)
		}
		var evResp struct {
			Events []PipelineEventRecord `json:"events"`
		}
		if err := json.Unmarshal(evRaw, &evResp); err != nil {
			t.Fatalf("unmarshal events response: %v", err)
		}
		kafkaFinished := map[string]string{}
		for _, ev := range evResp.Events {
			if ev.EventType == string(flowcore.EventNodeFinished) && ev.NodeKind == "kafka" {
				kafkaFinished[ev.NodeID] = ev.NodeOutput
			}
		}
		if kafkaFinished["pub_var"] != "Kafka write: 2 message(s)" {
			t.Fatalf("pub_var node_output = %q, want %q (all=%+v)", kafkaFinished["pub_var"], "Kafka write: 2 message(s)", kafkaFinished)
		}
		if kafkaFinished["sub_var"] != "Kafka read: 2 message(s)" {
			t.Fatalf("sub_var node_output = %q, want %q (all=%+v)", kafkaFinished["sub_var"], "Kafka read: 2 message(s)", kafkaFinished)
		}

		// Verify SSE streaming endpoint (/api/v1/execute/stream) streams kafka node events,
		// and verify consumer group offset commit: publishing 1 new message yields ONLY 1 message (offset 2), not 3!
		nextValB64 := base64.StdEncoding.EncodeToString([]byte("incremental-msg-3"))
		code, sseRaw := doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/execute/stream", "admin_user", "admin_pass", map[string]any{
			"file_xml": fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<pipeline name="kafka_sse_incremental">
  <flow>
    <kafka id="pub_inc" operation="write" brokers=%q topic="orders-var-topic"
           input_variable="INC_MSG" timeout="5s"/>
    <kafka id="sub_after_commit" operation="read" brokers=%q topic="orders-var-topic"
           group="orders-var-group" start_offset="earliest" output_variable="NEXT_BATCH" timeout="5s"/>
  </flow>
</pipeline>`, broker.Addr(), broker.Addr()),
			"vars": map[string]string{
				"INC_MSG": fmt.Sprintf(`[{"value":%q}]`, nextValB64),
			},
		}, nil)
		if code != http.StatusOK {
			t.Fatalf("POST /api/v1/execute/stream failed (%d): %s", code, sseRaw)
		}
		sseBody := string(sseRaw)
		if !strings.Contains(sseBody, `"kind":"kafka"`) || !strings.Contains(sseBody, `"node_id":"sub_after_commit"`) || !strings.Contains(sseBody, `Kafka read: 1 message(s)`) {
			t.Fatalf("expected SSE stream to include kafka node event and incremental 1-message committed read, got:\n%s", sseBody)
		}
	})

	t.Run("sqlite_to_kafka_and_transactional_kafka_to_sqlite_rollback_redelivery", func(t *testing.T) {
		sqlitePath := filepath.ToSlash(filepath.Join(t.TempDir(), "kafka_etl.db"))

		// 1. Seed SQLite outbox + inbox tables and publish outbox rows to Kafka
		pubSQLXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<pipeline name="sqlite_outbox_to_kafka">
  <databases>
    <database name="etl_db" driver="sqlite" connection_string=%q max_open_conns="1"/>
  </databases>
  <flow>
    <sql id="ddl" db="etl_db"><![CDATA[
      CREATE TABLE kafka_outbox ("key" BLOB, "value" BLOB, "headers" TEXT, "timestamp" TEXT);
      CREATE TABLE kafka_inbox (
        "topic" TEXT NOT NULL, "partition" INTEGER NOT NULL,
        "offset" INTEGER NOT NULL, "timestamp" TEXT NOT NULL,
        "key" BLOB, "value" BLOB, "headers" TEXT NOT NULL
      );
      INSERT INTO kafka_outbox ("key", "value", "headers", "timestamp")
      VALUES (CAST('acct-7' AS BLOB), CAST('settled' AS BLOB), '[{"key":"origin","value":"c3FsaXRl"}]', '2026-12-11T19:00:00Z');
    ]]></sql>
    <kafka id="publish_outbox" operation="write" brokers=%q topic="sqlite-events" db="etl_db" timeout="5s">
      SELECT "key", "value", "headers", "timestamp" FROM kafka_outbox
    </kafka>
  </flow>
</pipeline>`, sqlitePath, broker.Addr())

		code, raw := doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/execute", "admin_user", "admin_pass", map[string]any{
			"file_xml": pubSQLXML,
		}, nil)
		if code != http.StatusOK {
			t.Fatalf("SQLite -> Kafka pipeline failed (%d): %s", code, raw)
		}

		// 2. Consume inside <group transaction="true" db="etl_db"> that rolls back -> SQLite has 0 rows & Kafka offset NOT committed
		rollbackXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<pipeline name="kafka_to_sqlite_rollback">
  <databases>
    <database name="etl_db" driver="sqlite" connection_string=%q max_open_conns="1"/>
  </databases>
  <flow>
    <group id="tx_load" transaction="true" db="etl_db">
      <kafka id="consume_to_db" operation="read" brokers=%q topic="sqlite-events"
             group="sqlite-loader-grp" start_offset="earliest"
             db="etl_db" target_table="kafka_inbox" timeout="5s"/>
      <assert id="force_rollback" input_variable="UNSET_VAR" equals="expected" message="abort transaction"/>
    </group>
  </flow>
</pipeline>`, sqlitePath, broker.Addr())

		code, raw = doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/execute", "admin_user", "admin_pass", map[string]any{
			"file_xml": rollbackXML,
		}, nil)
		if code == http.StatusOK {
			t.Fatalf("expected rollback pipeline to return non-200 failure, got 200: %s", raw)
		}

		// 3. Re-run transactional consume without failing assert -> message redelivered into SQLite and committed!
		commitOutFile := filepath.ToSlash(filepath.Join(t.TempDir(), "inbox_count.txt"))
		commitXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<pipeline name="kafka_to_sqlite_commit">
  <databases>
    <database name="etl_db" driver="sqlite" connection_string=%q max_open_conns="1"/>
  </databases>
  <flow>
    <group id="tx_load_ok" transaction="true" db="etl_db">
      <kafka id="consume_to_db_ok" operation="read" brokers=%q topic="sqlite-events"
             group="sqlite-loader-grp" start_offset="earliest"
             db="etl_db" target_table="kafka_inbox" timeout="5s"/>
    </group>
    <sql id="verify_row" db="etl_db" output_variable="INBOX_SUMMARY">
      SELECT topic || ':' || CAST("key" AS TEXT) || ':' || CAST("value" AS TEXT) FROM kafka_inbox
    </sql>
    <file_save id="save_summary" file=%q input_variable="INBOX_SUMMARY"/>
  </flow>
</pipeline>`, sqlitePath, broker.Addr(), commitOutFile)

		code, raw = doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/execute", "admin_user", "admin_pass", map[string]any{
			"file_xml": commitXML,
		}, nil)
		if code != http.StatusOK {
			t.Fatalf("Kafka -> SQLite commit pipeline failed (%d): %s", code, raw)
		}
		summaryBytes, err := os.ReadFile(commitOutFile)
		if err != nil {
			t.Fatalf("read inbox summary: %v", err)
		}
		if !strings.Contains(string(summaryBytes), "sqlite-events:acct-7:settled") {
			t.Fatalf("unexpected SQLite inbox content after redelivery: %q", string(summaryBytes))
		}
	})

	t.Run("datadir_tls_path_confinement_and_error_formatting", func(t *testing.T) {
		origDataDir := apiSrv.cfg.DataDir
		apiSrv.cfg.DataDir = t.TempDir()
		defer func() { apiSrv.cfg.DataDir = origDataDir }()

		escapeXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<pipeline name="kafka_tls_escape">
  <flow>
    <kafka id="bad_tls_path" operation="read" brokers=%q topic="secure-topic"
           group="sec-grp" output_variable="OUT"
           tls="true" tls_ca_file="../outside-ca.pem" timeout="2s"/>
  </flow>
</pipeline>`, broker.Addr())

		ctx := context.WithValue(context.Background(), authUserContextKey, &APIUser{
			Username:   "admin_user",
			Permission: PermAll,
			IsActive:   true,
		})
		resp, execErr := apiSrv.ExecutePipeline(ctx, ExecutionRequest{
			FileXML: escapeXML,
			Format:  "markdown",
		}, nil)
		if execErr == nil {
			t.Fatalf("expected path traversal in tls_ca_file to fail under -data-dir, got nil error")
		}
		if resp == nil || len(resp.Results) != 1 {
			t.Fatalf("expected 1 ScriptResult on failed <kafka> node, got %+v (err=%v)", resp, execErr)
		}
		if strings.Contains(resp.FormattedOutput, "%!d") || !strings.Contains(resp.FormattedOutput, "invalid Kafka TLS file path") {
			t.Fatalf("expected clean formatted markdown error output without %%!d artifacts, got:\n%s", resp.FormattedOutput)
		}
		for _, fmtName := range []string{"text", "csv"} {
			formatted := formatScriptResults(fmtName, resp.Results)
			if strings.Contains(formatted, "%!d") || !strings.Contains(formatted, "invalid Kafka TLS file path") {
				t.Fatalf("formatScriptResults(%q) produced unexpected output: %s", fmtName, formatted)
			}
		}
		if errors.Is(execErr, context.DeadlineExceeded) {
			t.Fatalf("expected confinement failure before network I/O, got deadline exceeded")
		}
	})

	t.Run("read_without_commit_group_and_groupless_plus_idle_timeout", func(t *testing.T) {
		directFile := filepath.ToSlash(filepath.Join(t.TempDir(), "direct_peek.json"))
		peek1File := filepath.ToSlash(filepath.Join(t.TempDir(), "group_peek1.json"))
		peek2File := filepath.ToSlash(filepath.Join(t.TempDir(), "group_peek2.json"))
		idleFile := filepath.ToSlash(filepath.Join(t.TempDir(), "idle_empty.json"))

		keyB64 := base64.StdEncoding.EncodeToString([]byte("peek-99"))
		valB64 := base64.StdEncoding.EncodeToString([]byte("v153-peek-payload"))
		inputEnvelope := fmt.Sprintf(`[{"key":%q,"value":%q}]`, keyB64, valB64)

		pipelineXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<pipeline name="kafka_v153_peek_and_idle">
  <flow>
    <kafka id="pub_seed" operation="write" brokers=%q topic="peek-idle-topic"
           input_variable="SEED_MSGS" timeout="5s"/>
    <kafka id="direct_peek" operation="read" brokers=%q topic="peek-idle-topic"
           start_offset="earliest" commit_offsets="false"
           output_variable="DIRECT_OUT" timeout="5s"/>
    <file_save id="save_direct" file=%q input_variable="DIRECT_OUT"/>
    <kafka id="grp_peek_1" operation="read" brokers=%q topic="peek-idle-topic"
           group="peek-idle-grp" start_offset="earliest" commit_offsets="false"
           output_variable="PEEK_1" timeout="5s"/>
    <file_save id="save_peek_1" file=%q input_variable="PEEK_1"/>
    <kafka id="grp_peek_2" operation="read" brokers=%q topic="peek-idle-topic"
           group="peek-idle-grp" start_offset="earliest" commit_offsets="false"
           output_variable="PEEK_2" timeout="5s"/>
    <file_save id="save_peek_2" file=%q input_variable="PEEK_2"/>
    <kafka id="grp_commit" operation="read" brokers=%q topic="peek-idle-topic"
           group="peek-idle-grp" start_offset="earliest"
           output_variable="COMMITTED_OUT" timeout="5s"/>
    <kafka id="grp_idle_empty" operation="read" brokers=%q topic="peek-idle-topic"
           group="peek-idle-grp" start_offset="earliest"
           idle_timeout="60ms" timeout="5s"
           output_variable="IDLE_OUT"/>
    <file_save id="save_idle" file=%q input_variable="IDLE_OUT"/>
  </flow>
</pipeline>`,
			broker.Addr(),
			broker.Addr(), directFile,
			broker.Addr(), peek1File,
			broker.Addr(), peek2File,
			broker.Addr(),
			broker.Addr(), idleFile,
		)

		code, execRaw := doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/execute", "admin_user", "admin_pass", map[string]any{
			"file_xml": pipelineXML,
			"vars":     map[string]string{"SEED_MSGS": inputEnvelope},
		}, nil)
		if code != http.StatusOK {
			t.Fatalf("POST /api/v1/execute v1.5.3 peek+idle pipeline failed (%d): %s", code, execRaw)
		}
		var execResp ExecutionResponse
		if err := json.Unmarshal(execRaw, &execResp); err != nil {
			t.Fatalf("unmarshal ExecutionResponse: %v", err)
		}
		if execResp.Status != "succeeded" {
			t.Fatalf("expected status=succeeded, got %+v", execResp)
		}

		for _, path := range []string{directFile, peek1File, peek2File} {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			if !strings.Contains(string(raw), valB64) {
				t.Fatalf("expected %s to contain base64 payload %q, got: %s", path, valB64, string(raw))
			}
		}

		idleBytes, err := os.ReadFile(idleFile)
		if err != nil {
			t.Fatalf("read idle output file: %v", err)
		}
		if strings.TrimSpace(string(idleBytes)) != "[]" {
			t.Fatalf("expected empty JSON array from idle_timeout read, got: %s", string(idleBytes))
		}
	})
}
