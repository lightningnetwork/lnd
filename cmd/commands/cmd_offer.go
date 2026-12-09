//go:build invoicesrpc
// +build invoicesrpc

package commands

import (
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/invoicesrpc"
	"github.com/urfave/cli"
	"google.golang.org/protobuf/proto"
)

// CreateOfferCommand defines the lncli createoffer command.
var CreateOfferCommand = cli.Command{
	Name:     "createoffer",
	Category: "Offers",
	Usage:    "Create a new BOLT 12 offer.",
	Description: `
	Create a new BOLT 12 offer and persist it in the offer store.
	The encoded offer string (lno1...) is returned for sharing
	with payers. The node must run with --protocol.bolt12-offers.

	Offers without an amount can be created by omitting the
	--amt_msat flag. These offers allow the payer to specify the
	amount they wish to pay.

	The expiry can be set as a duration from now with --expiry, for
	example 1h or 168h, or as a timestamp with --absolute_expiry.

	The offer reaches the node over blinded paths, so a payer does not
	learn the node's identity from it. The routing.blinding options
	set the defaults for these paths, and the blinded path flags
	override them. With --public_node_id, the offer names the node's
	identity instead.`,
	Flags: []cli.Flag{
		cli.StringFlag{
			Name: "description",
			Usage: "a description of the payment purpose " +
				"to include in the offer " +
				"(required when amount is set)",
		},
		cli.Uint64Flag{
			Name: "amt_msat",
			Usage: "the amount in millisatoshis per item " +
				"(0 or omit for any-amount offers)",
		},
		cli.DurationFlag{
			Name: "expiry",
			Usage: "the duration from now after which the " +
				"offer expires, for example 1h " +
				"(cannot be used with --absolute_expiry)",
		},
		cli.Uint64Flag{
			Name: "absolute_expiry",
			Usage: "seconds since epoch after which the " +
				"offer expires (0 or omit for no " +
				"expiry)",
		},
		cli.Uint64Flag{
			Name: "quantity_max",
			Usage: "maximum number of items per invoice " +
				"(0 = unlimited, omit to disable " +
				"quantity selection)",
		},
		cli.BoolFlag{
			Name: "public_node_id",
			Usage: "name the node's identity in the offer " +
				"instead of reaching it through blinded " +
				"paths",
		},
		cli.UintFlag{
			Name: "min_real_blinded_hops",
			Usage: "the minimum number of real hops in a " +
				"blinded path, at least 1",
		},
		cli.UintFlag{
			Name: "num_blinded_hops",
			Usage: "the number of hops in each blinded path, " +
				"padded with dummy hops",
		},
		cli.UintFlag{
			Name:  "max_blinded_paths",
			Usage: "the maximum number of blinded paths",
		},
		cli.StringSliceFlag{
			Name: "blinded_path_omit_node",
			Usage: "the pub key (in hex) of a node not to " +
				"use on a blinded path; can be set " +
				"multiple times",
		},
	},
	Action: actionDecorator(createOffer),
}

// DecodeOfferCommand defines the lncli decodeoffer command.
var DecodeOfferCommand = cli.Command{
	Name:     "decodeoffer",
	Category: "Offers",
	Usage:    "Decode a BOLT 12 offer string.",
	Description: `
	Decode a bech32-encoded BOLT 12 offer string (lno1...) and
	display its fields. This is a stateless utility analogous to
	decodepayreq for BOLT 11.`,
	ArgsUsage: "offer_string",
	Flags: []cli.Flag{
		cli.StringFlag{
			Name:  "offer_string",
			Usage: "the bech32-encoded offer string (lno1...)",
		},
	},
	Action: actionDecorator(decodeOffer),
}

func decodeOffer(ctx *cli.Context) error {
	ctxc := getContext()
	client, cleanUp := getInvoicesClient(ctx)
	defer cleanUp()

	offer, err := flagOrArg(ctx, "offer_string")
	if err != nil {
		return err
	}

	resp, err := client.DecodeOffer(
		ctxc, &invoicesrpc.DecodeOfferRequest{
			Offer: offer,
		},
	)
	if err != nil {
		return err
	}

	printRespJSON(resp)

	return nil
}

// flagOrArg returns the value of the named flag if it is set, and the first
// positional argument otherwise.
func flagOrArg(ctx *cli.Context, name string) (string, error) {
	switch {
	case ctx.IsSet(name):
		return ctx.String(name), nil

	case ctx.Args().Present():
		return ctx.Args().First(), nil

	default:
		return "", fmt.Errorf("%s argument required", name)
	}
}

// ListOffersCommand defines the lncli listoffers command.
var ListOffersCommand = cli.Command{
	Name:     "listoffers",
	Category: "Offers",
	Usage:    "List the BOLT 12 offers of this node.",
	Description: `
	List the BOLT 12 offers of this node in creation order, with
	their offer hash and whether they are disabled. Pass the
	last_index_offset of a response as --index_offset to get the
	next page.`,
	Flags: []cli.Flag{
		cli.Uint64Flag{
			Name: "index_offset",
			Usage: "the index of the offer after which the " +
				"list starts",
		},
		cli.UintFlag{
			Name:  "max_offers",
			Usage: "the maximum number of offers to return",
			Value: 100,
		},
	},
	Action: actionDecorator(listOffers),
}

func listOffers(ctx *cli.Context) error {
	ctxc := getContext()
	client, cleanUp := getInvoicesClient(ctx)
	defer cleanUp()

	resp, err := client.ListOffers(ctxc, &invoicesrpc.ListOffersRequest{
		IndexOffset:  ctx.Uint64("index_offset"),
		NumMaxOffers: uint32(ctx.Uint("max_offers")),
	})
	if err != nil {
		return err
	}

	printRespJSON(resp)

	return nil
}

// DisableOfferCommand defines the lncli disableoffer command.
var DisableOfferCommand = cli.Command{
	Name:     "disableoffer",
	Category: "Offers",
	Usage:    "Disable a BOLT 12 offer of this node.",
	Description: `
	Disable the offer with the given hex-encoded offer hash. A
	disabled offer takes no new invoice requests and no new
	payments. It also takes no payments for the invoices it already
	issued.`,
	ArgsUsage: "offer_hash",
	Flags: []cli.Flag{
		cli.StringFlag{
			Name:  "offer_hash",
			Usage: "the hex-encoded offer hash",
		},
	},
	Action: actionDecorator(disableOffer),
}

// EnableOfferCommand defines the lncli enableoffer command.
var EnableOfferCommand = cli.Command{
	Name:     "enableoffer",
	Category: "Offers",
	Usage:    "Enable a BOLT 12 offer of this node.",
	Description: `
	Enable the offer with the given hex-encoded offer hash. An
	enabled offer takes new invoice requests and new payments again.`,
	ArgsUsage: "offer_hash",
	Flags: []cli.Flag{
		cli.StringFlag{
			Name:  "offer_hash",
			Usage: "the hex-encoded offer hash",
		},
	},
	Action: actionDecorator(enableOffer),
}

func disableOffer(ctx *cli.Context) error {
	return setOfferDisabled(ctx, true)
}

func enableOffer(ctx *cli.Context) error {
	return setOfferDisabled(ctx, false)
}

// setOfferDisabled disables the offer when disabled is true and enables it
// otherwise, through the invoices RPC.
func setOfferDisabled(ctx *cli.Context, disabled bool) error {
	ctxc := getContext()
	client, cleanUp := getInvoicesClient(ctx)
	defer cleanUp()

	offerHashStr, err := flagOrArg(ctx, "offer_hash")
	if err != nil {
		return err
	}

	offerHash, err := hex.DecodeString(offerHashStr)
	if err != nil {
		return fmt.Errorf("decode offer_hash: %w", err)
	}

	var resp proto.Message
	if disabled {
		resp, err = client.DisableOffer(
			ctxc, &invoicesrpc.DisableOfferRequest{
				OfferHash: offerHash,
			},
		)
	} else {
		resp, err = client.EnableOffer(
			ctxc, &invoicesrpc.EnableOfferRequest{
				OfferHash: offerHash,
			},
		)
	}
	if err != nil {
		return err
	}

	printRespJSON(resp)

	return nil
}

func createOffer(ctx *cli.Context) error {
	ctxc := getContext()
	client, cleanUp := getInvoicesClient(ctx)
	defer cleanUp()

	absoluteExpiry, err := offerExpiry(ctx, time.Now())
	if err != nil {
		return err
	}

	pathCfg, err := parseOfferPathCfg(ctx)
	if err != nil {
		return err
	}

	req := &invoicesrpc.CreateOfferRequest{
		Description:       ctx.String("description"),
		AmountMsat:        ctx.Uint64("amt_msat"),
		AbsoluteExpiry:    absoluteExpiry,
		PublicNodeId:      ctx.Bool("public_node_id"),
		BlindedPathConfig: pathCfg,
	}

	if ctx.IsSet("quantity_max") {
		qty := ctx.Uint64("quantity_max")
		req.QuantityMax = &qty
	}

	resp, err := client.CreateOffer(ctxc, req)
	if err != nil {
		return err
	}

	printRespJSON(resp)

	return nil
}

// parseOfferPathCfg returns the blinded path config that the flags set, or nil
// if they set none.
func parseOfferPathCfg(ctx *cli.Context) (*lnrpc.BlindedPathConfig, error) {
	var (
		cfg lnrpc.BlindedPathConfig
		set bool
	)

	if ctx.IsSet("min_real_blinded_hops") {
		minNumRealHops := uint32(ctx.Uint("min_real_blinded_hops"))
		cfg.MinNumRealHops = &minNumRealHops
		set = true
	}

	if ctx.IsSet("num_blinded_hops") {
		numHops := uint32(ctx.Uint("num_blinded_hops"))
		cfg.NumHops = &numHops
		set = true
	}

	if ctx.IsSet("max_blinded_paths") {
		maxPaths := uint32(ctx.Uint("max_blinded_paths"))
		cfg.MaxNumPaths = &maxPaths
		set = true
	}

	for _, pubKey := range ctx.StringSlice("blinded_path_omit_node") {
		pubKeyBytes, err := hex.DecodeString(pubKey)
		if err != nil {
			return nil, err
		}

		cfg.NodeOmissionList = append(cfg.NodeOmissionList, pubKeyBytes)
		set = true
	}

	switch {
	case !set:
		return nil, nil

	case ctx.Bool("public_node_id"):
		return nil, errors.New("the blinded path flags cannot be " +
			"used with --public_node_id")
	}

	return &cfg, nil
}

// offerExpiry returns the absolute expiry of the offer in seconds since
// epoch, from either --expiry relative to now or --absolute_expiry. Zero
// means no expiry.
func offerExpiry(ctx *cli.Context, now time.Time) (uint64, error) {
	if !ctx.IsSet("expiry") {
		return ctx.Uint64("absolute_expiry"), nil
	}

	if ctx.IsSet("absolute_expiry") {
		return 0, errors.New("use either --expiry or " +
			"--absolute_expiry, not both")
	}

	expiry := ctx.Duration("expiry")
	if expiry <= 0 {
		return 0, errors.New("--expiry must be positive")
	}

	return uint64(now.Add(expiry).Unix()), nil
}
