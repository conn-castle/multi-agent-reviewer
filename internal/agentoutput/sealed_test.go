package agentoutput_test

import (
	"bytes"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
)

func TestSpoolSealsAtFourMiBAndReportsCeiling(t *testing.T) {
	const block = agentoutput.SealBytes
	data := bytes.Repeat([]byte{0, 0xff, '\n', 0x05}, block/4)
	parts := 0
	identity := agentoutput.Invocation{Local: "localinvocation1"}
	spool := agentoutput.NewSpool(identity, false, func(p agentoutput.SealedPart) {
		parts++
		if p.Sequence != parts || p.Identity != identity {
			t.Fatalf("part %d identity: %+v", parts, p.Identity)
		}
		if parts == 1 {
			if len(p.Records) != 2 || p.Records[0].Stream != "stdout" || p.Records[1].Stream != "diagnostic-1" ||
				p.Records[0].Call != 1 || p.Records[1].Call != 2 || p.Records[1].Invocation != 4 || !p.Records[1].Redacted {
				t.Fatalf("record identities lost")
			}
			want := append(bytes.Clone(data[:block-1]), 'x')
			body, _, err := agentoutput.EncodeSealedPart(p)
			if err != nil {
				t.Fatal(err)
			}
			got, info, err := agentoutput.DecodeSealedPart(body)
			if err != nil || info.Bytes != block || !bytes.Equal(append(got.Records[0].Data, got.Records[1].Data...), want) {
				t.Fatalf("first part did not round trip: %+v %v", info, err)
			}
		}
	})
	spool.Add(agentoutput.ScreenedRecord{Stream: "stdout", Call: 1, Invocation: 1, Data: data[:block-1]})
	if parts != 0 {
		t.Fatal("spool sealed early")
	}
	spool.Add(agentoutput.ScreenedRecord{Stream: "diagnostic-1", Call: 2, Invocation: 4, Redacted: true, Data: []byte("x")})
	for range agentoutput.RetainedBytes/block - 1 {
		spool.Add(agentoutput.ScreenedRecord{Stream: "stderr", Call: 3, Invocation: 1, Data: data})
	}
	spool.Add(agentoutput.ScreenedRecord{Stream: "stdout", Call: 3, Data: []byte("lost")})
	final, kept, lost := spool.Finish()
	if parts != 32 || final.Sequence != 33 || len(final.Records) != 0 || kept != agentoutput.RetainedBytes || lost != 4 {
		t.Fatalf("parts=%d final=%d kept=%d lost=%d", parts, final.Sequence, kept, lost)
	}
}

func TestSealedCaptureTaskARNPartitions(t *testing.T) {
	for _, task := range []string{
		"arn:aws:ecs:us-east-1:123456789012:task/review/0123456789abcdef",
		"arn:aws-cn:ecs:cn-north-1:123456789012:task/review/0123456789abcdef",
		"arn:aws-us-gov:ecs:us-gov-west-1:123456789012:task/review/0123456789abcdef",
	} {
		t.Run(task, func(t *testing.T) {
			identity := agentoutput.Invocation{ECS: task}
			part, _, _ := agentoutput.NewSpool(identity, false, nil).Finish()
			raw, _, err := agentoutput.EncodeSealedPart(part)
			if err != nil {
				t.Fatal(err)
			}
			loaded, _, err := agentoutput.DecodeSealedPart(raw)
			if err != nil || loaded.Identity != identity {
				t.Fatalf("capture task = %q, error = %v", loaded.Identity.ECS, err)
			}
		})
	}
	for _, task := range []string{
		"arn:aws:ecs:us-east-1:123456789012:task/0123456789abcdef",
		"arn:aws-us-gov:ecs:us-gov-west-1:not-an-account:task/review/0123456789abcdef",
	} {
		part, _, _ := agentoutput.NewSpool(agentoutput.Invocation{ECS: task}, false, nil).Finish()
		if _, _, err := agentoutput.EncodeSealedPart(part); err == nil {
			t.Errorf("accepted malformed task ARN %q", task)
		}
	}
}
