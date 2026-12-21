package server

import (
	"strings"
	"testing"
)

func Test915_TerminatorMLXFinalInline(t *testing.T) {
	const finalUsage = `{"prompt_tokens":30,"completion_tokens":3,"total_tokens":33,"prompt_tokens_details":{"cached_tokens":0},"generation_duration":7.04,"provenance":"final"}`
	const final = `{"id":"c915","object":"chat.completion.chunk","model":"test-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":` + finalUsage + `}`
	const want = `{"choices":[],"id":"c915","model":"test-model","object":"chat.completion.chunk","usage":` + finalUsage + `}`
	const standard = `{"id":"c915","choices":[],"usage":{"total_tokens":33,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":0},"prompt_tokens":30}}`
	for _, tc := range []struct {
		name     string
		settings streamCase844
		frames   []string
		usage    string
	}{
		{"local", streamCase844{enabled: true}, []string{data844, final, done844}, want},
		{"configured", streamCase844{includeUsage: true, localCompatible: true, ticker: true}, []string{data844, final, done844}, want},
		{"resume", streamCase844{enabled: true, resume: true, disconnect: true}, []string{data844, final, done844}, want},
		{"matching_standard", streamCase844{enabled: true}, []string{data844, final, standard, done844}, standard},
		{"matching_standard_resume", streamCase844{enabled: true, resume: true, disconnect: true}, []string{data844, final, standard, done844}, standard},
		{"conflicting_standard", streamCase844{enabled: true}, []string{data844, final, strings.Replace(standard, `"cached_tokens":0`, `"cached_tokens":1`, 1), done844}, ""},
		{"provisional", streamCase844{enabled: true}, []string{data844, strings.Replace(final, `"final"`, `"partial"`, 1), done844}, ""},
		{"missing_done", streamCase844{enabled: true}, []string{data844, final}, ""},
		{"duplicate_counters", streamCase844{enabled: true}, []string{data844, strings.Replace(final, `"total_tokens":33`, `"total_tokens":33,"total_tokens":33`, 1), done844}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := runStream844(t, tc.settings, tc.frames...)
			assertStream844(t, body, tc.usage)
			var frames []string
			for _, line := range strings.Split(body, "\n") {
				if data, ok := strings.CutPrefix(line, "data: "); ok {
					frames = append(frames, data)
				}
			}
			wantCount := 3
			if tc.settings.disconnect {
				wantCount--
			}
			if tc.usage != "" {
				wantCount++
			}
			if len(frames) != wantCount {
				t.Fatalf("expected content, finish, optional usage, and DONE in order: %s", body)
			}
			finishIndex := 1
			if tc.settings.disconnect {
				finishIndex--
			}
			if !tc.settings.disconnect && !strings.Contains(frames[0], `"content":"OK"`) {
				t.Fatalf("missing content before finish: %s", body)
			}
			if !strings.Contains(frames[finishIndex], `"finish_reason":"stop"`) {
				t.Fatalf("missing finish choice before usage: %s", body)
			}
		})
	}
}
