package qqapi

import "testing"

func TestUploadPartBoundsUsesOneBasedIndexes(t *testing.T) {
	tests := []struct {
		name      string
		index     int
		blockSize int64
		fileSize  int64
		wantStart int64
		wantEnd   int64
		wantError bool
	}{
		{name: "single part", index: 1, blockSize: 10, fileSize: 6, wantStart: 0, wantEnd: 6},
		{name: "first full part", index: 1, blockSize: 4, fileSize: 10, wantStart: 0, wantEnd: 4},
		{name: "last partial part", index: 3, blockSize: 4, fileSize: 10, wantStart: 8, wantEnd: 10},
		{name: "zero based index", index: 0, blockSize: 4, fileSize: 10, wantError: true},
		{name: "part past end", index: 4, blockSize: 4, fileSize: 10, wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start, end, err := uploadPartBounds(tt.index, tt.blockSize, tt.fileSize)
			if tt.wantError {
				if err == nil {
					t.Fatalf("expected an error, got bounds %d:%d", start, end)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if start != tt.wantStart || end != tt.wantEnd {
				t.Fatalf("unexpected bounds %d:%d, want %d:%d", start, end, tt.wantStart, tt.wantEnd)
			}
		})
	}
}
