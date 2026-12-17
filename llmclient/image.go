package llmclient

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
)

// Image is an image the model is shown with a user's text: a photo of a
// receipt, say, or a scanned form. Preparing it (resizing, rotating,
// rendering a PDF page) is the caller's business; it is sent as it is.
type Image struct {
	// MediaType is "image/jpeg", "image/png" or "image/webp", written
	// exactly so, and must be what Data is.
	MediaType string
	Data      []byte
}

// DefaultMaxImageBytes is the largest image a completer sends unless
// WithMaxImageBytes says otherwise: room for a phone photo of a page. It
// is a bound on what one request can carry, not any provider's limit;
// base64 grows an image by a third on the way.
const DefaultMaxImageBytes = 10 << 20

var imageMediaTypes = []string{"image/jpeg", "image/png", "image/webp"}

// validate checks img is one every provider can be sent. Errors name the
// media type, never the data, which can be the user's.
func (img *Image) validate() error {
	if !slices.Contains(imageMediaTypes, img.MediaType) {
		return fmt.Errorf("media type %q is not one of image/jpeg, image/png, image/webp", img.MediaType)
	}
	if len(img.Data) == 0 {
		return fmt.Errorf("%s image has no data", img.MediaType)
	}
	// Ollama is sent the bytes without their media type, so a mislabelled
	// image would only show up as a model's confusion; the magic bytes are
	// checked here instead, the same for every provider.
	if sniffed := http.DetectContentType(img.Data); sniffed != img.MediaType {
		return fmt.Errorf("data is not %s (it reads as %s)", img.MediaType, sniffed)
	}
	return nil
}

// dataURL is img as an RFC 2397 data URL, as OpenAI-style APIs take an
// inline image.
func (img *Image) dataURL() string {
	return "data:" + img.MediaType + ";base64," + base64.StdEncoding.EncodeToString(img.Data)
}

func validateImages(images []Image) error {
	for i := range images {
		if err := images[i].validate(); err != nil {
			return fmt.Errorf("image %d: %w", i, err)
		}
	}
	return nil
}

// checkImageSizes refuses an image over limit bytes. It is the completer's
// check, not Validate's, since the cap is the completer's option.
func checkImageSizes(images []Image, limit int) error {
	for i := range images {
		if n := len(images[i].Data); n > limit {
			return fmt.Errorf("image %d (%s) is %d bytes, over the %d byte limit", i, images[i].MediaType, n, limit)
		}
	}
	return nil
}

// checkRequestImages is the whole image check for a Request.
func checkRequestImages(r *Request, limit int) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if err := checkImageSizes(r.Images, limit); err != nil {
		return fmt.Errorf("llmclient: %w", err)
	}
	return nil
}

func checkChatImageSizes(msgs []Message, limit int) error {
	for i := range msgs {
		if err := checkImageSizes(msgs[i].Images, limit); err != nil {
			return fmt.Errorf("llmclient: message %d: %w", i, err)
		}
	}
	return nil
}
