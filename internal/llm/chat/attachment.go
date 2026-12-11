package chat

import (
	"errors"
	"fmt"
	"strings"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

// Attachment size caps applied by every adapter and by the Hub loader. They are
// deliberately small enough to keep a single multimodal turn inside provider
// request limits while still allowing full-page PDFs and screenshots.
const (
	// DefaultMaxAttachmentBytes bounds one inline image/PDF payload (20 MiB).
	DefaultMaxAttachmentBytes int64 = 20 * 1024 * 1024
	// DefaultMaxTotalAttachmentBytes bounds all inline attachments in one turn (40 MiB).
	DefaultMaxTotalAttachmentBytes int64 = 40 * 1024 * 1024
)

// Attachment contract errors. They are shared by adapters, the Hub LLM gateway,
// and the storage-backed attachment loader so callers can map them to stable
// RPC codes without inspecting provider error strings.
var (
	// ErrUnsupportedAttachment reports an attachment the adapter cannot forward.
	ErrUnsupportedAttachment = errors.New("chat: attachment content blocks require inlined bytes")
	// ErrAttachmentTooLarge reports an attachment/turn that exceeds the size cap.
	ErrAttachmentTooLarge = errors.New("chat: attachment exceeds size limit")
	// ErrAttachmentInvalid reports missing/corrupt attachment metadata.
	ErrAttachmentInvalid = errors.New("chat: invalid attachment")
	// ErrAttachmentNotFound reports an unknown, cross-workspace, or tombstoned attachment.
	ErrAttachmentNotFound = errors.New("chat: attachment not found")
	// ErrAttachmentUnavailable reports a verified attachment whose bytes cannot be loaded.
	ErrAttachmentUnavailable = errors.New("chat: attachment unavailable")
)

// AttachmentMediaKind classifies the small set of MIME types multimodal
// providers accept as native content parts.
type AttachmentMediaKind string

const (
	AttachmentKindImage AttachmentMediaKind = "image"
	AttachmentKindPDF   AttachmentMediaKind = "pdf"
)

// AttachmentLimits bounds inline attachment payloads for one chat turn.
type AttachmentLimits struct {
	MaxAttachmentBytes int64
	MaxTotalBytes      int64
}

// DefaultAttachmentLimits returns the process-wide default attachment caps.
func DefaultAttachmentLimits() AttachmentLimits {
	return AttachmentLimits{
		MaxAttachmentBytes: DefaultMaxAttachmentBytes,
		MaxTotalBytes:      DefaultMaxTotalAttachmentBytes,
	}
}

func (l AttachmentLimits) withDefaults() AttachmentLimits {
	if l.MaxAttachmentBytes <= 0 {
		l.MaxAttachmentBytes = DefaultMaxAttachmentBytes
	}
	if l.MaxTotalBytes <= 0 {
		l.MaxTotalBytes = DefaultMaxTotalAttachmentBytes
	}
	return l
}

// NormalizeAttachmentMIMEType lowercases a MIME type and strips parameters.
// The non-standard "image/jpg" spelling is normalized to "image/jpeg".
func NormalizeAttachmentMIMEType(mimeType string) string {
	normalized := strings.ToLower(strings.TrimSpace(mimeType))
	if idx := strings.IndexByte(normalized, ';'); idx >= 0 {
		normalized = strings.TrimSpace(normalized[:idx])
	}
	if normalized == "image/jpg" {
		return "image/jpeg"
	}
	return normalized
}

// ClassifyAttachmentMIME reports whether mimeType is an accepted image or PDF.
func ClassifyAttachmentMIME(mimeType string) (AttachmentMediaKind, bool) {
	switch NormalizeAttachmentMIMEType(mimeType) {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return AttachmentKindImage, true
	case "application/pdf":
		return AttachmentKindPDF, true
	default:
		return "", false
	}
}

// SupportedAttachmentMIME reports whether an adapter can forward mimeType as a
// native multimodal part. The Hub rejects other MIME types instead of silently
// downgrading them to text.
func SupportedAttachmentMIME(mimeType string) bool {
	_, ok := ClassifyAttachmentMIME(mimeType)
	return ok
}

// ValidateAttachmentBlock validates one inline attachment block: non-empty
// bytes, an allowed image/PDF MIME type, a filename safe to forward, a declared
// size consistent with the bytes, and the per-attachment cap. Error messages
// include the attachment ID but never any payload bytes.
func ValidateAttachmentBlock(block ChatBlock, limits AttachmentLimits) error {
	if block.Type != protocol.BlockTypeAttachment {
		return nil
	}
	limits = limits.withDefaults()

	label := attachmentLabel(block)
	if len(block.AttachmentData) == 0 {
		if strings.TrimSpace(block.AttachmentID) == "" {
			return fmt.Errorf("%w: %s is missing attachment_id", ErrInvalidRequest, label)
		}
		return fmt.Errorf("%w: %s has no inline bytes", ErrUnsupportedAttachment, label)
	}
	mimeType := NormalizeAttachmentMIMEType(block.AttachmentMIMEType)
	if mimeType == "" {
		return fmt.Errorf("%w: %s is missing mime type", ErrAttachmentInvalid, label)
	}
	if !SupportedAttachmentMIME(mimeType) {
		return fmt.Errorf("%w: %s has unsupported mime type %q", ErrUnsupportedAttachment, label, mimeType)
	}
	if int64(len(block.AttachmentData)) > limits.MaxAttachmentBytes {
		return fmt.Errorf("%w: %s is %d bytes, per-attachment limit is %d bytes",
			ErrAttachmentTooLarge, label, len(block.AttachmentData), limits.MaxAttachmentBytes)
	}
	if block.AttachmentSize > 0 && block.AttachmentSize != int64(len(block.AttachmentData)) {
		return fmt.Errorf("%w: %s declared size %d does not match %d bytes",
			ErrAttachmentInvalid, label, block.AttachmentSize, len(block.AttachmentData))
	}
	if err := validateAttachmentFilename(block.AttachmentFilename); err != nil {
		return fmt.Errorf("%w: %s: %v", ErrAttachmentInvalid, label, err)
	}
	return nil
}

// ValidateAttachmentMessages enforces per-attachment and total size caps plus
// the allowed MIME set for every attachment block in a chat request. Adapters
// call it before serializing a payload; the Hub calls it again after loading
// bytes from storage (defense in depth against a compromised loader).
func ValidateAttachmentMessages(messages []ChatMessage, limits AttachmentLimits) error {
	limits = limits.withDefaults()

	var total int64
	for mi := range messages {
		for bi := range messages[mi].Blocks {
			block := messages[mi].Blocks[bi]
			if block.Type != protocol.BlockTypeAttachment {
				continue
			}
			if err := ValidateAttachmentBlock(block, limits); err != nil {
				return err
			}
			total += int64(len(block.AttachmentData))
			if total > limits.MaxTotalBytes {
				return fmt.Errorf("%w: total inline attachments are %d bytes, limit is %d bytes",
					ErrAttachmentTooLarge, total, limits.MaxTotalBytes)
			}
		}
	}
	return nil
}

// validateAttachments applies the provider-neutral caps and then rejects MIME
// types/roles the target adapter cannot represent. allowAttachments=false keeps
// Ollama's explicit rejection contract.
func validateAttachments(provider string, messages []ChatMessage, allowAttachments, allowPDF bool) error {
	if err := ValidateAttachmentMessages(messages, DefaultAttachmentLimits()); err != nil {
		if errors.Is(err, ErrInvalidRequest) {
			return err
		}
		return fmt.Errorf("%s: %w", provider, err)
	}

	for mi := range messages {
		role := strings.ToLower(strings.TrimSpace(messages[mi].Role))
		for bi := range messages[mi].Blocks {
			block := messages[mi].Blocks[bi]
			if block.Type != protocol.BlockTypeAttachment {
				continue
			}
			label := attachmentLabel(block)
			if !allowAttachments {
				return fmt.Errorf("%w: %s cannot forward %s; attach images/PDFs to a multimodal provider",
					ErrUnsupportedAttachment, provider, label)
			}
			if role != "" && role != "user" {
				return fmt.Errorf("%w: %s only supports attachments in user messages (got %q for %s)",
					ErrUnsupportedAttachment, provider, role, label)
			}
			kind, ok := ClassifyAttachmentMIME(block.AttachmentMIMEType)
			if !ok {
				return fmt.Errorf("%w: %s cannot forward %s with mime type %q",
					ErrUnsupportedAttachment, provider, label, block.AttachmentMIMEType)
			}
			if kind == AttachmentKindPDF && !allowPDF {
				return fmt.Errorf("%w: %s cannot forward PDF %s (PDF file input is not enabled for this provider)",
					ErrUnsupportedAttachment, provider, label)
			}
		}
	}
	return nil
}

func attachmentLabel(block ChatBlock) string {
	if id := strings.TrimSpace(block.AttachmentID); id != "" {
		return fmt.Sprintf("attachment %q", id)
	}
	if name := strings.TrimSpace(block.AttachmentFilename); name != "" {
		return fmt.Sprintf("attachment %q", name)
	}
	return "attachment"
}

func validateAttachmentFilename(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return nil
	}
	if len(trimmed) > 255 {
		return errors.New("filename exceeds 255 characters")
	}
	if strings.ContainsAny(trimmed, "/\\\x00\r\n") {
		return errors.New("filename contains path separators or control characters")
	}
	if trimmed == "." || trimmed == ".." {
		return errors.New("filename is not a valid file name")
	}
	return nil
}
