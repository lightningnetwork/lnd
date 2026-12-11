#!/bin/bash

# DIR is set to the directory of this script.
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

source "$DIR/.env"

# Global variables to keep track of which Bob and Dave container
# to use. Once Bob and Dave is upgraded to the PR version, this
# variable must be updated to 'bob-pr' and 'dave-pr` respectively.
BOB=bob
DAVE=dave

# upgrade_node shuts down the stable container for a node (currently
# Bob or Dave), upgrades the compose variables, rebuilds the PR version,
# and starts it.
function upgrade_node() {
  local node="$1"
  local pr="${node}-pr"
  local var_name="$(echo "$node" | tr '[:lower:]' '[:upper:]')"

  # Shutdown the stable node.
  compose_stop "$node"

  # Upgrade the compose variables so that the node configuration
  # is swapped out for the PR version.
  compose_upgrade

  # Export the PR version of the node.
  export "$var_name"="$pr"

  # Force the rebuild of the PR version of the container.
  compose_rebuild "$pr"

  # This should now start the PR version of the node.
  compose_start "$pr"
}

# wait_for_nodes waits for all the nodes in the argument list to
# start.
function wait_for_nodes() {
  local nodes=("$@")

  for node in "${nodes[@]}"; do
    wait_for_node $node
  done
  echo "🏎️ All nodes have started!"
}

# wait_for_node waits for the given node in the cluster to start, with a timeout.
wait_for_node() {
  if [[ $# -ne 1 ]]; then
      echo "❌ Error: wait_for_node requires exactly 1 argument (node)"
      echo "Usage: wait_for_node <node>"
      return 1
  fi

  local node="$1"
  local start_time=$(date +%s)

  echo -n "⌛ Waiting for $node to start (timeout: ${TIMEOUT}s)"

  while ! $node state 2>/dev/null | grep -q SERVER_ACTIVE; do
      echo -n "."
      sleep 0.5

      # Check if timeout has been reached
      local elapsed_time=$(( $(date +%s) - start_time ))
      if [[ $elapsed_time -ge $TIMEOUT ]]; then
          echo
          echo "❌ Error: Timeout after $TIMEOUT seconds waiting for $node to start"
          return 1
      fi
  done

  echo
  echo "✅ $node has started"
}

# do_for is a generic function to execute a command for a set of nodes.
do_for() {
  if [[ $# -lt 2 ]]; then
      echo "❌ Error: do_for requires at least 2 arguments (function and nodes)"
      echo "Usage: do_for <function> [node1] [node2] [node3]..."
      return 1
  fi

  local func="$1"
  shift
  local nodes=("$@")

  for node in "${nodes[@]}"; do
      "$func" "$node"
  done
}

# setup_network sets up the basic A <> B <> C <> D network.
function setup_network() {
  setup_bitcoin

  wait_for_nodes alice bob charlie dave

  do_for fund_node alice bob charlie dave
  mine 6
  do_for wait_for_chain_sync alice bob charlie dave

  connect_nodes alice bob
  connect_nodes bob charlie
  connect_nodes charlie dave

  open_channel alice bob
  open_channel bob charlie
  open_channel charlie dave

  echo "Set up network: Alice <-> Bob <-> Charlie <-> Dave"

  mine 7

  # Wait for each node to learn its public channels before refreshing local
  # policies. Initial policy updates can be sent before the announcement is
  # public and never reach remote nodes.
  wait_graph_sync alice 3
  wait_graph_sync bob 3
  wait_graph_sync charlie 3
  wait_graph_sync dave 3
  sync_channel_policies 3
}

# sync_channel_policies has every node advertise its channel policies, then
# waits until every node knows both directed policies of all channels. A relayed
# update can be lost, and a node only queries channels it doesn't know during a
# historical sync, so a policy that is missing is never fetched again. Each
# attempt advertises a different base fee, as a node drops an update with the
# same policy as a keep-alive and doesn't relay it.
sync_channel_policies() {
  local num_chans="$1"
  local attempt node

  for attempt in 1 2 3; do
    for node in alice bob charlie dave; do
      advertise_channel_policies "$node" $((1000 + attempt)) || return 1
    done

    for node in alice bob charlie dave; do
      wait_graph_policies "$node" "$num_chans" || continue 2
    done

    return 0
  done

  echo "❌ Error: channel policies did not reach every node" >&2
  return 1
}

# wait_for_chain_sync waits until the node's wallet has caught up with the
# chain, as a channel can't be opened before that.
wait_for_chain_sync() {
  local node="$1"
  local deadline=$((SECONDS + TIMEOUT))

  until "$node" getinfo 2>/dev/null | jq -e '.synced_to_chain' > /dev/null; do
    if (( SECONDS >= deadline )); then
      echo "❌ Error: $node did not sync to chain within ${TIMEOUT}s" >&2
      return 1
    fi
    sleep 1
  done
}

# fund_node funds the specified node with 5 BTC.
function fund_node() {
  local node="$1"

  ADDR=$( $node newaddress p2wkh | jq .address -r)

  bitcoin sendtoaddress "$ADDR" 5 > /dev/null

  echo "💰 Funded $node with 5 BTC"
}

# connect_nodes connects two specified nodes.
function connect_nodes() {
  if [[ $# -ne 2 ]]; then
      echo "❌ Error: connect_nodes requires exactly 2 arguments (node1 and node2)"
      echo "Usage: connect_nodes <node1> <node2>"
      return 1
  fi

  local node1="$1"
  local node2="$2"

  echo -ne "📞 Connecting $node1 to $node2...\r"

  KEY_2=$( $node2 getinfo | jq .identity_pubkey -r)

  $node1 connect "$KEY_2"@$node2:9735 > /dev/null

  echo -ne "                        \r"
  echo "📞 Connected $node1 to $node2"
}

# open_channel opens a channel between two specified nodes.
function open_channel() {
  if [[ $# -ne 2 ]]; then
      echo "❌ Error: open_channel requires exactly 2 arguments (node1 and node2)"
      echo "Usage: open_channel <node1> <node2>"
      return 1
  fi

  local node1="$1"
  local node2="$2"

  KEY_2=$( $node2 getinfo | jq .identity_pubkey -r)

  $node1 openchannel --node_key "$KEY_2" --local_amt 15000000 --push_amt 7000000 > /dev/null

  echo "🔗 Opened channel between $node1 and $node2"
}

# Announce a policy with the given base fee for all of this node's channels.
advertise_channel_policies() {
  local node="$1"
  local base_fee="$2"
  local result
  result=$("$node" updatechanpolicy --base_fee_msat "$base_fee" \
    --fee_rate_ppm 1 --time_lock_delta 80) || return 1

  if ! jq -e '.failed_updates | length == 0' <<< "$result" > /dev/null; then
    echo "❌ Error: $node could not reannounce its channel policies: $result" >&2
    return 1
  fi
}

# Wait for all channel announcements before refreshing local policies.
wait_graph_sync() {
  if [[ $# -ne 2 ]]; then
    echo "Usage: wait_graph_sync <node> <num_chans>"
    return 1
  fi

  local node="$1"
  local num_chans="$2"
  local deadline=$((SECONDS + GRAPH_SYNC_TIMEOUT))
  local graph

  while :; do
    if graph=$("$node" describegraph) && jq -e --argjson count "$num_chans" \
      '(.edges | length) == $count' <<< "$graph" > /dev/null; then
      echo "👀 $node sees all $num_chans channels!"
      return 0
    fi

    if (( SECONDS >= deadline )); then
      echo "❌ Error: $node did not learn all $num_chans channels within ${GRAPH_SYNC_TIMEOUT}s" >&2
      return 1
    fi
    sleep 1
  done
}

# Wait until the node knows both directed policies of all its channels.
wait_graph_policies() {
  local node="$1"
  local num_chans="$2"
  local deadline=$((SECONDS + GRAPH_SYNC_TIMEOUT))
  local graph

  until graph=$("$node" describegraph) && jq -e --argjson count \
    "$num_chans" '(.edges | length) == $count and
    all(.edges[]; .node1_policy != null and .node2_policy != null)' \
    <<< "$graph" > /dev/null; do

    if (( SECONDS >= deadline )); then
      echo "⚠️ $node is missing channel policies after ${GRAPH_SYNC_TIMEOUT}s" >&2
      return 1
    fi
    sleep 1
  done

  echo "👀 $node sees the policies of all $num_chans channels!"
}

# A channel announcement can arrive before its routing policies. Wait for the
# route we actually need, without attempting or retrying the payment itself.
wait_for_route() {
  local from_node="$1"
  local to_node="$2"
  local amount="$3"
  local deadline=$((SECONDS + GRAPH_SYNC_TIMEOUT))
  local info dest output

  info=$("$to_node" getinfo) || return 1
  dest=$(jq -er '.identity_pubkey' <<< "$info") || return 1

  until output=$("$from_node" queryroutes "$dest" "$amount" 2>&1) &&
    jq -e '.routes | length > 0' <<< "$output" > /dev/null; do
    if (( SECONDS >= deadline )); then
      echo "❌ Error: no route from $from_node to $to_node for $amount sat within ${GRAPH_SYNC_TIMEOUT}s" >&2
      echo "$output" >&2
      return 1
    fi
    sleep 1
  done
}

# send_payment attempts to send a payment between two specified nodes.
send_payment() {
  if [[ $# -ne 2 ]]; then
      echo "❌ Error: send_payment requires exactly 2 arguments (from_node and to_node)"
      echo "Usage: send_payment <from_node> <to_node>"
      return 1
  fi

  local from_node="$1"
  local to_node="$2"
  local amount=10000

  wait_for_route "$from_node" "$to_node" "$amount" || return 1

  # Generate invoice and capture error output
  local invoice_output
  if ! invoice_output=$("$to_node" addinvoice "$amount" 2>&1); then
      echo "❌ Error: Failed to generate invoice from $to_node"
      echo "📜 Details: $invoice_output"
      return 1
  fi

  # Extract payment request
  local PAY_REQ
  PAY_REQ=$(echo "$invoice_output" | jq -r '.payment_request')

  # Ensure invoice creation was successful
  if [[ -z "$PAY_REQ" || "$PAY_REQ" == "null" ]]; then
      echo "❌ Error: Invoice response did not contain a valid payment request."
      echo "📜 Raw Response: $invoice_output"
      return 1
  fi

  # Send payment and capture error output
  local payment_output
  if ! payment_output=$($from_node payinvoice --force "$PAY_REQ" 2>&1); then
      echo "❌ Error: Payment failed from $from_node to $to_node"
      echo "📜 Details: $payment_output"
      return 1
  fi

  echo "💸 Payment sent from $from_node to $to_node"
}

# print_version prints the commit hash that the given node is running.
print_version() {
  if [[ $# -ne 1 ]]; then
      echo "❌ Error: print_version requires exactly 1 argument (node)"
      echo "Usage: print_version <node>"
      return 1
  fi

  local node="$1"

  # Get the commit hash
  local commit_hash
  commit_hash=$($node version 2>/dev/null | jq -r '.lnd.commit_hash' | sed 's/^[ \t]*//')

  # Ensure commit hash is retrieved
  if [[ -z "$commit_hash" || "$commit_hash" == "null" ]]; then
      echo "❌ Error: Could not retrieve commit hash for $node"
      return 1
  fi

  echo "ℹ️ $node is running on commit $commit_hash"
}

# wait_for_active_chans waits for a node to have the expected number of active channels.
wait_for_active_chans() {
  if [[ $# -ne 2 ]]; then
      echo "❌ Error: wait_for_active_chans requires exactly 2 arguments (node and expected_active_channels)"
      echo "Usage: wait_for_active_chans <node> <num_channels>"
      return 1
  fi

  local node="$1"
  local expected_channels="$2"

  echo "🟠 Waiting for $node to have exactly $expected_channels active channels..."

  while :; do
      # Get the active channel count
      local active_count
      active_count=$($node --network=regtest listchannels 2>/dev/null | jq '[.channels[] | select(.active == true)] | length')

      # Ensure active_count is a valid number
      if [[ "$active_count" =~ ^[0-9]+$ ]]; then
          echo -ne "⌛ $node sees $active_count active channels...\r"

          # Exit loop only if the expected number of channels is active
          if [[ "$active_count" -eq "$expected_channels" ]]; then
              break
          fi
      fi

      sleep 1
  done

  echo
  echo "🟢 $node now has exactly $expected_channels active channels!"
}

# collect_logs copies the lnd log file from each running container into a
# local ./logs directory. Call this before compose_down so logs are available
# for CI artifact upload even after the cluster is torn down.
function collect_logs() {
  local log_dir="$DIR/logs"
  mkdir -p "$log_dir"

  for node in alice bob charlie dave bob-pr dave-pr; do
    if docker ps -a --format '{{.Names}}' | grep -q "^${node}$"; then
      docker logs "$node" > "$log_dir/${node}.log" 2>&1 || true
    fi
  done

  echo "📋 Logs collected in $log_dir"
}

# mine mines a number of blocks on the regtest network. If no
# argument is provided, it defaults to 6 blocks.
function mine() {
  NUMBLOCKS="${1-6}"
  bitcoin generatetoaddress "$NUMBLOCKS" "$(bitcoin getnewaddress "" legacy)" > /dev/null
}

# setup_bitcoin performs various operations on the regtest bitcoind node
# so that it is ready to be used by the Lightning nodes and so that it can
# be used to fund the nodes.
function setup_bitcoin() {
  echo "🔗 Setting up Bitcoin node"
  bitcoin createwallet miner  > /dev/null

  ADDR_BTC=$(bitcoin getnewaddress "" legacy)
  bitcoin generatetoaddress 106 "$ADDR_BTC" > /dev/null
  bitcoin getbalance > /dev/null

  echo "🔗 Bitcoin node is set up"
}

function bitcoin() {
  docker exec -i -u bitcoin bitcoind bitcoin-cli -regtest -rpcuser=lightning -rpcpassword=lightning "$@"
}

function alice() {
  docker exec -i alice lncli --network regtest "$@"
}

function bob() {
  docker exec -i "$BOB" lncli --network regtest "$@"
}

function bob-pr() {
  docker exec -i bob-pr lncli --network regtest "$@"
}

function charlie() {
  docker exec -i charlie lncli --network regtest "$@"
}

function dave() {
  docker exec -i "$DAVE" lncli --network regtest "$@"
}

function dave-pr() {
  docker exec -i dave-pr lncli --network regtest "$@"
}

