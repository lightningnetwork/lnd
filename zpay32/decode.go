package zpay32

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/address/v2/bech32"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnwire"
)

const (
	fallbackVersionWitness    = txscript.BaseSegwitWitnessVersion
	fallbackVersionTaproot    = txscript.TaprootWitnessVersion
	fallbackVersionPubkeyHash = 17
	fallbackVersionScriptHash = 18
)

var (
	// errAmbiguousSignatureBoundary is returned when the same signed byte
	// stream admits more than one valid HRP and data interpretation.
	errAmbiguousSignatureBoundary = errors.New(
		"ambiguous invoice signature boundary",
	)

	// ErrInvalidUTF8Description is returned if the invoice description is
	// not valid UTF-8.
	ErrInvalidUTF8Description = errors.New("description is not valid UTF-8")

	// ErrLengthNotMultipleOfHopHint is returned if the length of the route
	// hint data is not a multiple of the hop hint length.
	ErrLengthNotMultipleOfHopHint = errors.New("length is not a multiple " +
		"of hop hint length")

	// ErrEmptyRouteHint is returned if the route hint field contains no hop
	// data.
	ErrEmptyRouteHint = errors.New("route hint field contains no hop data")
)

// DecodeOption is a type that can be used to supply functional options to the
// Decode function.
type DecodeOption func(*decodeOptions)

// WithKnownFeatureBits is a functional option that overwrites the set of
// known feature bits. If not set, then LND's lnwire.Features variable will be
// used by default.
func WithKnownFeatureBits(features map[lnwire.FeatureBit]string) DecodeOption {
	return func(options *decodeOptions) {
		options.knownFeatureBits = features
	}
}

// WithErrorOnUnknownFeatureBit is a functional option that will cause the
// Decode function to return an error if the decoded invoice contains an unknown
// feature bit.
func WithErrorOnUnknownFeatureBit() DecodeOption {
	return func(options *decodeOptions) {
		options.errorOnUnknownFeature = true
	}
}

// decodeOptions holds the set of Decode options.
type decodeOptions struct {
	knownFeatureBits      map[lnwire.FeatureBit]string
	errorOnUnknownFeature bool
	skipBoundaryCheck     bool
}

// withSkipBoundaryCheck prevents recursive ambiguity checks while validating
// an alternate interpretation of the same signed bytes.
func withSkipBoundaryCheck() DecodeOption {
	return func(options *decodeOptions) {
		options.skipBoundaryCheck = true
	}
}

// newDecodeOptions constructs the default decodeOptions struct.
func newDecodeOptions() *decodeOptions {
	return &decodeOptions{
		knownFeatureBits:      lnwire.Features,
		errorOnUnknownFeature: false,
	}
}

// Decode parses the provided encoded invoice and returns a decoded Invoice if
// it is valid by BOLT-0011 and matches the provided active network.
func Decode(invoice string, net *chaincfg.Params, opts ...DecodeOption) (
	*Invoice, error) {

	return decode(invoice, net, lnwire.ValidateBoltText, opts...)
}

// DecodeStoredInvoice decodes a previously persisted local invoice for
// historical display. It accepts legacy UTF-8 descriptions while retaining
// signature and structural checks. Use Decode for external payment requests.
func DecodeStoredInvoice(invoice string, net *chaincfg.Params) (
	*Invoice, error) {

	return decode(invoice, net, func(data []byte) error {
		if !utf8.Valid(data) {
			return lnwire.ErrInvalidBoltTextUTF8
		}

		return nil
	})
}

func decode(invoice string, net *chaincfg.Params,
	validateDescription func([]byte) error, opts ...DecodeOption) (
	*Invoice, error) {

	options := newDecodeOptions()
	for _, o := range opts {
		o(options)
	}

	var decodedInvoice Invoice

	// Before bech32 decoding the invoice, make sure that it is not too large.
	// This is done as an anti-DoS measure since bech32 decoding is expensive.
	if len(invoice) > maxInvoiceLength {
		return nil, ErrInvoiceTooLarge
	}

	// Decode the invoice using the modified bech32 decoder.
	hrp, data, err := decodeBech32(invoice)
	if err != nil {
		return nil, err
	}

	// We expect the human-readable part to at least have ln + one char
	// encoding the network.
	if len(hrp) < 3 {
		return nil, fmt.Errorf("hrp too short")
	}

	// First two characters of HRP should be "ln".
	if hrp[:2] != "ln" {
		return nil, fmt.Errorf("prefix should be \"ln\"")
	}

	// The next characters should be a valid prefix for a segwit BIP173
	// address that match the active network except for signet where we add
	// an additional "s" to differentiate it from the older testnet3 (Core
	// devs decided to use the same hrp for signet as for testnet3 which is
	// not optimal for LN). See
	// https://github.com/lightningnetwork/lightning-rfc/pull/844 for more
	// information.
	expectedPrefix := net.Bech32HRPSegwit
	if net.Name == chaincfg.SigNetParams.Name {
		expectedPrefix = "tbs"
	}
	if !strings.HasPrefix(hrp[2:], expectedPrefix) {
		return nil, fmt.Errorf(
			"invoice not for current active network '%s'", net.Name)
	}
	decodedInvoice.Net = net

	// Optionally, if there's anything left of the HRP after ln + the segwit
	// prefix, we try to decode this as the payment amount.
	var netPrefixLength = len(expectedPrefix) + 2
	if len(hrp) > netPrefixLength {
		amount, err := decodeAmount(hrp[netPrefixLength:])
		if err != nil {
			return nil, err
		}
		decodedInvoice.MilliSat = &amount
	}

	// Everything except the last 520 bits of the data encodes the invoice's
	// timestamp and tagged fields.
	if len(data) < signatureBase32Len {
		return nil, errors.New("short invoice")
	}
	invoiceData := data[:len(data)-signatureBase32Len]

	// Parse the timestamp and tagged fields, and fill the Invoice struct.
	if err := parseData(
		&decodedInvoice, invoiceData, net, validateDescription,
	); err != nil {
		return nil, err
	}

	// The last 520 bits (104 groups) make up the signature.
	sigBase32 := data[len(data)-signatureBase32Len:]
	sigBase256, err := bech32.ConvertBits(sigBase32, 5, 8, true)
	if err != nil {
		return nil, err
	}
	sig, err := lnwire.NewSigFromWireECDSA(sigBase256[:64])
	if err != nil {
		return nil, err
	}
	recoveryID := sigBase256[64]

	// The signature is over the hrp + the data the invoice, encoded in
	// base 256.
	taggedDataBytes, err := bech32.ConvertBits(invoiceData, 5, 8, true)
	if err != nil {
		return nil, err
	}

	toSign := append([]byte(hrp), taggedDataBytes...)

	// We expect the signature to be over the single SHA-256 hash of that
	// data.
	hash := chainhash.HashB(toSign)

	// If the destination pubkey was provided as a tagged field, use that
	// to verify the signature, if not do public key recovery.
	if decodedInvoice.Destination != nil {
		signature, err := sig.ToSignature()
		if err != nil {
			return nil, fmt.Errorf("unable to deserialize "+
				"signature: %v", err)
		}
		if !signature.Verify(hash, decodedInvoice.Destination) {
			return nil, fmt.Errorf("invalid invoice signature")
		}

		// BOLT 11 only lets a reader accept a high-S signature when it
		// recovers the public key from it. With an explicit `n` field
		// the signature must be in low-S form.
		var sigS btcec.ModNScalar
		sigS.SetByteSlice(sig.RawBytes()[32:64])
		if sigS.IsOverHalfOrder() {
			return nil, ErrHighSSignature
		}
	} else {
		headerByte := recoveryID + 27 + 4
		compactSign := append([]byte{headerByte}, sig.RawBytes()...)
		pubkey, _, err := ecdsa.RecoverCompact(compactSign, hash)
		if err != nil {
			return nil, err
		}
		decodedInvoice.Destination = pubkey
	}

	// If no feature vector was decoded, populate an empty one.
	if decodedInvoice.Features == nil {
		decodedInvoice.Features = lnwire.NewFeatureVector(
			nil, options.knownFeatureBits,
		)
	}

	// Now that we have created the invoice, make sure it has the required
	// fields set.
	if err := validateInvoice(&decodedInvoice); err != nil {
		return nil, err
	}

	if options.errorOnUnknownFeature {
		// Make sure that we understand all the required feature bits
		// in the invoice.
		unknownFeatureBits := decodedInvoice.Features.
			UnknownRequiredFeatures()

		if len(unknownFeatureBits) > 0 {
			errStr := fmt.Sprintf("invoice contains " +
				"unknown feature bits:")

			for _, bit := range unknownFeatureBits {
				errStr += fmt.Sprintf(" %d,", bit)
			}

			return nil, errors.New(strings.TrimRight(errStr, ","))
		}
	}

	if !options.skipBoundaryCheck {
		err := validateSignatureBoundary(
			hrp, netPrefixLength, taggedDataBytes, invoiceData,
			sigBase32, net, options,
		)
		if err != nil {
			return nil, err
		}
	}

	return &decodedInvoice, nil
}

const maxWriterAmountLength = 21

// validateSignatureBoundary verifies that the signed byte stream has only one
// valid interpretation that could have been produced by an lnd invoice writer.
// BOLT 11 signs the HRP concatenated with the zero-padded data bytes, but does
// not sign either boundary or the number of five-bit data groups.
func validateSignatureBoundary(hrp string, netPrefixLength int,
	signedData []byte, invoiceData, sigBase32 []byte, net *chaincfg.Params,
	options *decodeOptions) error {

	signedPayload := make([]byte, 0, len(hrp)+len(signedData))
	signedPayload = append(signedPayload, hrp...)
	signedPayload = append(signedPayload, signedData...)

	maxHrpLength := min(
		len(signedPayload), netPrefixLength+maxWriterAmountLength,
	)

	alternateOpts := []DecodeOption{
		WithKnownFeatureBits(options.knownFeatureBits),
		withSkipBoundaryCheck(),
	}
	if options.errorOnUnknownFeature {
		alternateOpts = append(
			alternateOpts, WithErrorOnUnknownFeatureBit(),
		)
	}

	for hrpLength :=
		netPrefixLength; hrpLength <= maxHrpLength; hrpLength++ {
		candidateHrp := string(signedPayload[:hrpLength])
		amount := candidateHrp[netPrefixLength:]
		if !candidateValidAmount(amount) {
			continue
		}

		dataParts, err := base32DataRepresentations(
			signedPayload[hrpLength:],
		)
		if err != nil {
			return err
		}

		for _, dataPart := range dataParts {
			if hrpLength == len(hrp) &&
				bytes.Equal(dataPart, invoiceData) {

				continue
			}

			if len(dataPart) < timestampBase32Len {
				continue
			}

			candidateData := make(
				[]byte, 0, len(dataPart)+len(sigBase32),
			)
			candidateData = append(candidateData, dataPart...)
			candidateData = append(candidateData, sigBase32...)

			candidate, err := bech32.Encode(
				candidateHrp, candidateData,
			)
			if err != nil {
				continue
			}

			_, err = Decode(candidate, net, alternateOpts...)
			if err == nil {
				return errAmbiguousSignatureBoundary
			}
		}
	}

	return nil
}

// candidateValidAmount reports whether an HRP amount is one that Decode
// accepts, including an empty amount. It is at least as permissive as the
// amount parse in Decode, so that every reading Decode would accept is tried as
// an alternate reading, whether or not lnd would write it.
func candidateValidAmount(amount string) bool {
	if amount == "" {
		return true
	}
	if len(amount) > maxWriterAmountLength {
		return false
	}

	_, err := decodeAmount(amount)

	return err == nil
}

// base32DataRepresentations returns every five-bit group sequence whose
// zero-padded byte conversion equals data. For a fixed byte length, there are
// at most two possible group counts.
func base32DataRepresentations(data []byte) ([][]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}

	groups, err := bech32.ConvertBits(data, 8, 5, true)
	if err != nil {
		return nil, err
	}

	minGroups := 8*(len(data)-1)/5 + 1
	maxGroups := 8 * len(data) / 5

	var representations [][]byte
	for numGroups := minGroups; numGroups <= maxGroups; numGroups++ {
		if numGroups > len(groups) {
			continue
		}

		candidate := bytes.Clone(groups[:numGroups])
		decoded, err := bech32.ConvertBits(candidate, 5, 8, true)
		if err != nil || !bytes.Equal(decoded, data) {
			continue
		}

		representations = append(representations, candidate)
	}

	return representations, nil
}

// parseData parses the data part of the invoice. It expects base32 data
// returned from the bech32.Decode method, except signature.
func parseData(invoice *Invoice, data []byte, net *chaincfg.Params,
	validateDescription func([]byte) error) error {

	// It must contain the timestamp, encoded using 35 bits (7 groups).
	if len(data) < timestampBase32Len {
		return fmt.Errorf("data too short: %d", len(data))
	}

	t, err := parseTimestamp(data[:timestampBase32Len])
	if err != nil {
		return err
	}
	invoice.Timestamp = time.Unix(int64(t), 0)

	// The rest are tagged parts.
	tagData := data[7:]

	return parseTaggedFields(invoice, tagData, net, validateDescription)
}

// parseTimestamp converts a 35-bit timestamp (encoded in base32) to uint64.
func parseTimestamp(data []byte) (uint64, error) {
	if len(data) != timestampBase32Len {
		return 0, fmt.Errorf("timestamp must be 35 bits, was %d",
			len(data)*5)
	}

	return base32ToUint64(data)
}

// parseTaggedFields takes the base32 encoded tagged fields of the invoice, and
// fills the Invoice struct accordingly.
func parseTaggedFields(invoice *Invoice, fields []byte, net *chaincfg.Params,
	validateDescription func([]byte) error) error {

	var (
		index           int
		paymentHashSeen bool
		paymentAddrSeen bool
	)

	for len(fields)-index > 0 {
		// If there are less than 3 groups to read, there cannot be more
		// interesting information, as we need the type (1 group) and
		// length (2 groups).
		//
		// This means the last tagged field is broken.
		if len(fields)-index < 3 {
			return ErrBrokenTaggedField
		}

		typ := fields[index]
		dataLength, err := parseFieldDataLength(fields[index+1 : index+3])
		if err != nil {
			return err
		}

		// If we don't have enough field data left to read this length,
		// return error.
		if len(fields) < index+3+int(dataLength) {
			return ErrInvalidFieldLength
		}
		base32Data := fields[index+3 : index+3+int(dataLength)]

		// Advance the index in preparation for the next iteration.
		index += 3 + int(dataLength)

		switch typ {
		case fieldTypeP:
			if paymentHashSeen {
				return ErrDuplicatePaymentHash
			}
			paymentHashSeen = true

			invoice.PaymentHash, err = parse32Bytes(base32Data)

		case fieldTypeS:
			if paymentAddrSeen {
				return ErrDuplicatePaymentAddr
			}
			paymentAddrSeen = true

			addr, err := parse32Bytes(base32Data)
			if err != nil {
				return err
			}
			invoice.PaymentAddr = fn.Some(*addr)

		case fieldTypeD:
			if invoice.Description != nil {
				// We skip the field if we have already seen a
				// supported one.
				continue
			}

			invoice.Description, err = parseDescription(
				base32Data, validateDescription,
			)

		case fieldTypeM:
			if invoice.Metadata != nil {
				// We skip the field if we have already seen a
				// supported one.
				continue
			}

			invoice.Metadata, err = parseMetadata(base32Data)

		case fieldTypeN:
			if invoice.Destination != nil {
				// BOLT 11 only requires exactly one `p` and
				// one `s` field, so for a repeated field we
				// keep the first one we saw.
				continue
			}

			invoice.Destination, err = parseDestination(base32Data)

		case fieldTypeH:
			if invoice.DescriptionHash != nil {
				// BOLT 11 only requires exactly one `p` and
				// one `s` field, so for a repeated field we
				// keep the first one we saw.
				continue
			}

			invoice.DescriptionHash, err = parse32Bytes(base32Data)

		case fieldTypeX:
			if invoice.expiry != nil {
				// We skip the field if we have already seen a
				// supported one.
				continue
			}

			invoice.expiry, err = parseExpiry(base32Data)

		case fieldTypeC:
			if invoice.minFinalCLTVExpiry != nil {
				// We skip the field if we have already seen a
				// supported one.
				continue
			}

			invoice.minFinalCLTVExpiry, err =
				parseMinFinalCLTVExpiry(base32Data)

		case fieldTypeF:
			if invoice.FallbackAddr != nil {
				// We skip the field if we have already seen a
				// supported one.
				continue
			}

			invoice.FallbackAddr, err = parseFallbackAddr(
				base32Data, net,
			)

		case fieldTypeR:
			// An `r` field can be included in an invoice multiple
			// times, so we won't skip it if we have already seen
			// one.
			routeHint, err := parseRouteHint(base32Data)
			if err != nil {
				return err
			}

			invoice.RouteHints = append(
				invoice.RouteHints, routeHint,
			)

		case fieldType9:
			if invoice.Features != nil {
				// We skip the field if we have already seen a
				// supported one.
				continue
			}

			invoice.Features, err = parseFeatures(base32Data)

		case fieldTypeB:
			blindedPaymentPath, err := parseBlindedPaymentPath(
				base32Data,
			)
			if err != nil {
				return err
			}

			invoice.BlindedPaymentPaths = append(
				invoice.BlindedPaymentPaths, blindedPaymentPath,
			)

		default:
			// Ignore unknown type.
		}

		// Check if there was an error from parsing any of the tagged
		// fields and return it.
		if err != nil {
			return err
		}
	}

	return nil
}

// parseFieldDataLength converts the two byte slice into a uint16.
func parseFieldDataLength(data []byte) (uint16, error) {
	if len(data) != 2 {
		return 0, fmt.Errorf("data length must be 2 bytes, was %d",
			len(data))
	}

	return uint16(data[0])<<5 | uint16(data[1]), nil
}

// parse32Bytes converts a 256-bit value (encoded in base32) to *[32]byte. This
// can be used for payment hashes, description hashes, payment addresses, etc.
func parse32Bytes(data []byte) (*[32]byte, error) {
	var paymentHash [32]byte

	// BOLT 11 requires a reader to fail on a fixed length field (p, h, s,
	// n) with the wrong length, rather than skip it.
	if len(data) != hashBase32Len {
		return nil, fmt.Errorf("%w: got %d groups, expected %d",
			ErrInvalidFixedFieldLength, len(data), hashBase32Len)
	}

	hash, err := bech32.ConvertBits(data, 5, 8, false)
	if err != nil {
		return nil, err
	}

	copy(paymentHash[:], hash)

	return &paymentHash, nil
}

// parseDescription converts the data (encoded in base32) into a string to use
// as the description.
func parseDescription(data []byte, validateDescription func([]byte) error) (
	*string, error) {

	base256Data, err := bech32.ConvertBits(data, 5, 8, false)
	if err != nil {
		return nil, err
	}

	if err := validateDescription(base256Data); err != nil {
		return nil, invoiceDescriptionError(err)
	}

	description := string(base256Data)

	return &description, nil
}

// parseMetadata converts the data (encoded in base32) into a byte slice to use
// as the metadata.
func parseMetadata(data []byte) ([]byte, error) {
	return bech32.ConvertBits(data, 5, 8, false)
}

// parseDestination converts the data (encoded in base32) into a 33-byte public
// key of the payee node.
func parseDestination(data []byte) (*btcec.PublicKey, error) {
	// BOLT 11 requires a reader to fail on a destination field that
	// doesn't have a length of 53, rather than skip it.
	if len(data) != pubKeyBase32Len {
		return nil, fmt.Errorf("%w: got %d groups, expected %d",
			ErrInvalidFixedFieldLength, len(data), pubKeyBase32Len)
	}

	base256Data, err := bech32.ConvertBits(data, 5, 8, false)
	if err != nil {
		return nil, err
	}

	return btcec.ParsePubKey(base256Data)
}

// parseExpiry converts the data (encoded in base32) into the expiry time.
func parseExpiry(data []byte) (*time.Duration, error) {
	expiry, err := base32ToUint64(data)
	if err != nil {
		return nil, err
	}

	duration := time.Duration(expiry) * time.Second

	return &duration, nil
}

// parseMinFinalCLTVExpiry converts the data (encoded in base32) into a uint64
// to use as the minFinalCLTVExpiry.
func parseMinFinalCLTVExpiry(data []byte) (*uint64, error) {
	expiry, err := base32ToUint64(data)
	if err != nil {
		return nil, err
	}

	return &expiry, nil
}

// parseFallbackAddr converts the data (encoded in base32) into a fallback
// on-chain address.
func parseFallbackAddr(data []byte,
	net *chaincfg.Params) (address.Address, error) {

	// Checks if the data is empty or contains a version without an address.
	if len(data) < 2 {
		return nil, fmt.Errorf("empty fallback address field")
	}

	var addr address.Address

	version := data[0]
	switch version {
	case fallbackVersionWitness:
		witness, err := bech32.ConvertBits(data[1:], 5, 8, false)
		if err != nil {
			return nil, err
		}

		switch len(witness) {
		case 20:
			addr, err = address.NewAddressWitnessPubKeyHash(
				witness, net,
			)
		case 32:
			addr, err = address.NewAddressWitnessScriptHash(
				witness, net,
			)
		default:
			return nil, fmt.Errorf("unknown witness program length %d",
				len(witness))
		}

		if err != nil {
			return nil, err
		}
	case fallbackVersionTaproot:
		witness, err := bech32.ConvertBits(data[1:], 5, 8, false)
		if err != nil {
			return nil, err
		}
		addr, err = address.NewAddressTaproot(witness, net)
		if err != nil {
			return nil, err
		}
	case fallbackVersionPubkeyHash:
		pubKeyHash, err := bech32.ConvertBits(data[1:], 5, 8, false)
		if err != nil {
			return nil, err
		}

		addr, err = address.NewAddressPubKeyHash(pubKeyHash, net)
		if err != nil {
			return nil, err
		}
	case fallbackVersionScriptHash:
		scriptHash, err := bech32.ConvertBits(data[1:], 5, 8, false)
		if err != nil {
			return nil, err
		}

		addr, err = address.NewAddressScriptHashFromHash(
			scriptHash, net,
		)
		if err != nil {
			return nil, err
		}
	default:
		// Ignore unknown version.
	}

	return addr, nil
}

// parseRouteHint converts the data (encoded in base32) into an array containing
// one or more routing hop hints that represent a single route hint.
func parseRouteHint(data []byte) ([]HopHint, error) {
	base256Data, err := bech32.ConvertBits(data, 5, 8, false)
	if err != nil {
		return nil, err
	}

	// Check that base256Data is a multiple of hopHintLen.
	if len(base256Data)%hopHintLen != 0 {
		return nil, ErrLengthNotMultipleOfHopHint
	}

	// Check for empty route hint
	if len(base256Data) == 0 {
		return nil, ErrEmptyRouteHint
	}

	var routeHint []HopHint

	for len(base256Data) > 0 {
		hopHint := HopHint{}
		hopHint.NodeID, err = btcec.ParsePubKey(base256Data[:33])
		if err != nil {
			return nil, err
		}
		hopHint.ChannelID = binary.BigEndian.Uint64(base256Data[33:41])
		hopHint.FeeBaseMSat = binary.BigEndian.Uint32(base256Data[41:45])
		hopHint.FeeProportionalMillionths = binary.BigEndian.Uint32(base256Data[45:49])
		hopHint.CLTVExpiryDelta = binary.BigEndian.Uint16(base256Data[49:51])

		routeHint = append(routeHint, hopHint)

		base256Data = base256Data[51:]
	}

	return routeHint, nil
}

// parseBlindedPaymentPath attempts to parse a BlindedPaymentPath from the given
// byte slice.
func parseBlindedPaymentPath(data []byte) (*BlindedPaymentPath, error) {
	base256Data, err := bech32.ConvertBits(data, 5, 8, false)
	if err != nil {
		return nil, err
	}

	return DecodeBlindedPayment(bytes.NewReader(base256Data))
}

// parseFeatures decodes any feature bits directly from the base32
// representation.
func parseFeatures(data []byte) (*lnwire.FeatureVector, error) {
	rawFeatures := lnwire.NewRawFeatureVector()
	err := rawFeatures.DecodeBase32(bytes.NewReader(data), len(data))
	if err != nil {
		return nil, err
	}

	return lnwire.NewFeatureVector(rawFeatures, lnwire.Features), nil
}

// base32ToUint64 converts a base32 encoded number to uint64.
func base32ToUint64(data []byte) (uint64, error) {
	// Maximum that fits in uint64 is ceil(64 / 5) = 12 groups.
	if len(data) > 13 {
		return 0, fmt.Errorf("cannot parse data of length %d as uint64",
			len(data))
	}

	val := uint64(0)
	for i := 0; i < len(data); i++ {
		val = val<<5 | uint64(data[i])
	}
	return val, nil
}
