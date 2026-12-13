package core

const (
	ebmlHeaderID  = 0x1a45dfa3
	ebmlDocTypeID = 0x4282
	webmSegmentID = 0x18538067
	webmTracksID  = 0x1654ae6b
	webmEntryID   = 0xae
	webmTypeID    = 0x83
)

// IsAudioOnlyWebM checks the track declarations, not the filename or MIME
// supplied by a browser. A complete Tracks element is required; a prefix with
// no usable track declaration must not turn arbitrary video into a recording.
func IsAudioOnlyWebM(raw []byte) bool {
	id, header, rest, complete := readEBMLElement(raw)
	if id != ebmlHeaderID || !complete || !hasWebMDocType(header) {
		return false
	}
	for len(rest) > 0 {
		var segment []byte
		id, segment, rest, complete = readEBMLElement(rest)
		if id == webmSegmentID {
			return webmAudioTracks(segment)
		}
		if !complete {
			return false
		}
	}
	return false
}

func hasWebMDocType(header []byte) bool {
	for len(header) > 0 {
		id, body, rest, complete := readEBMLElement(header)
		if !complete {
			return false
		}
		if id == ebmlDocTypeID {
			return string(body) == "webm"
		}
		header = rest
	}
	return false
}

func webmAudioTracks(segment []byte) bool {
	for len(segment) > 0 {
		id, data, rest, complete := readEBMLElement(segment)
		if !complete {
			return false
		}
		if id == webmTracksID {
			return onlyWebMAudioEntries(data)
		}
		segment = rest
	}
	return false
}

func onlyWebMAudioEntries(tracks []byte) bool {
	hasAudio := false
	for len(tracks) > 0 {
		id, entry, rest, complete := readEBMLElement(tracks)
		if !complete {
			return false
		}
		if id == webmEntryID {
			if !webmAudioEntry(entry) {
				return false
			}
			hasAudio = true
		}
		tracks = rest
	}
	return hasAudio
}

func webmAudioEntry(entry []byte) bool {
	audio := false
	for len(entry) > 0 {
		id, body, rest, complete := readEBMLElement(entry)
		if !complete {
			return false
		}
		if id == webmTypeID {
			if audio || len(body) != 1 || body[0] != 2 {
				return false
			}
			audio = true
		}
		entry = rest
	}
	return audio
}

// readEBMLElement returns the available bytes of an incomplete segment, but
// callers require complete bounded elements for headers, tracks and entries.
func readEBMLElement(raw []byte) (id uint64, body, rest []byte, complete bool) {
	id, idSize, _ := ebmlVINT(raw, false)
	if idSize == 0 || idSize > 4 {
		return 0, nil, nil, false
	}
	length, sizeBytes, unknown := ebmlVINT(raw[idSize:], true)
	if sizeBytes == 0 {
		return 0, nil, nil, false
	}
	body = raw[idSize+sizeBytes:]
	if unknown || length > uint64(len(body)) {
		return id, body, nil, false
	}
	return id, body[:length], body[length:], true
}

func ebmlVINT(raw []byte, sizeField bool) (value uint64, length int, unknown bool) {
	if len(raw) == 0 || raw[0] == 0 {
		return 0, 0, false
	}
	length = 1
	marker := byte(0x80)
	for raw[0]&marker == 0 {
		marker >>= 1
		length++
	}
	if len(raw) < length {
		return 0, 0, false
	}
	value = uint64(raw[0])
	if sizeField {
		value &= uint64(marker - 1)
	}
	for _, b := range raw[1:length] {
		value = value<<8 | uint64(b)
	}
	return value, length, sizeField && value == 1<<(7*length)-1
}
