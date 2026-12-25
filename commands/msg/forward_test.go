package msg

import (
	"reflect"
	"testing"

	"git.sr.ht/~rjarry/aerc/models"
)

func leaf(mime, sub string) *models.BodyStructure {
	return &models.BodyStructure{MIMEType: mime, MIMESubType: sub}
}

func multi(sub string, parts ...*models.BodyStructure) *models.BodyStructure {
	return &models.BodyStructure{MIMEType: "multipart", MIMESubType: sub, Parts: parts}
}

func TestForwardAttachesFilesNotTheSameTextAgain(t *testing.T) {
	tests := []struct {
		name string
		mail *models.BodyStructure
		text []int
		want [][]int
	}{
		{"plain mail", leaf("text", "plain"), nil, nil},
		{"text and photo", multi("mixed", leaf("text", "plain"), leaf("image", "jpeg")),
			[]int{1}, [][]int{{2}}},
		{"newsletter", multi("alternative", leaf("text", "plain"), leaf("text", "html")),
			[]int{1}, nil},
		{"invitation", multi("alternative", leaf("text", "plain"), leaf("text", "html"),
			leaf("text", "calendar")), []int{1}, [][]int{{3}}},
		{"html with picture and quote", multi("mixed",
			multi("alternative", leaf("text", "plain"),
				multi("related", leaf("text", "html"), leaf("image", "png"))),
			leaf("application", "pdf")), []int{1, 1}, [][]int{{1, 2, 2}, {2}}},
		{"text, photo, more text", multi("mixed", leaf("text", "plain"),
			leaf("image", "jpeg"), leaf("text", "plain")), []int{1}, [][]int{{2}, {3}}},
	}
	for _, tt := range tests {
		if got := attachedParts(tt.mail, tt.text); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: attaches %v, want %v", tt.name, got, tt.want)
		}
	}
}
