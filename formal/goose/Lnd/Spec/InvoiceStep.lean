module
@[expose] public section
/-
Pure functional spec of `invoices/invfsm` (states.go, entry.go, row.go and
events.go), transcribed one Go function per Lean def.

Go's enum types are `uint64`, so every enum is a `BitVec 64` here and every
`switch` keeps its `default` arm: the transcription is total over all values a
caller can pass, not only the named constants. Arithmetic on times wraps, as
it does in Go.

`Event.nil` is the nil `Event` interface (the sealed interface cannot hold any
other type). Rows and states are never nil pointers: the Goose specifications
require non-nil ones.
-/
namespace InvFsm

abbrev W := BitVec 64

-- HtlcState
def HtlcAccepted : W := 1
def HtlcPending : W := 2
def HtlcSettled : W := 3
def HtlcCanceled : W := 4
def HtlcLost : W := 5
-- InvoiceState
def InvoiceOpen : W := 1
def InvoiceAccepted : W := 2
def InvoicePending : W := 3
def InvoiceSettled : W := 4
def InvoiceCanceled : W := 5
-- Op
def OpNone : W := 0
def OpLook : W := 1
def OpPay : W := 2
def OpAdd : W := 3
def OpSettle : W := 4
def OpCancel : W := 5
def OpExpire : W := 6
def OpFinalize : W := 7
def OpTimeout : W := 8
def OpRefresh : W := 9
-- Source
def SourceNone : W := 0
def SourceRebuilt : W := 1
def SourceSpontaneous : W := 2
-- Result
def ResultOk : W := 0
def ResultMissing : W := 1
def ResultRefused : W := 2
def ResultUnknown : W := 3
-- ReplyKind
def ReplyDone : W := 1
def ReplyRefused : W := 2
def ReplyError : W := 3
def ReplyFresh : W := 4
def ReplyMissing : W := 5
def ReplySettle : W := 6
def ReplyFail : W := 7
def ReplyHeld : W := 8
-- Act
def ActNone : W := 0
def ActJoin : W := 1
def ActAccept : W := 2
def ActRelease : W := 3
def ActCancelSet : W := 4
def ActCancelHtlc : W := 5
def ActCancelInvoice : W := 6
def ActSettle : W := 7
def ActFinalize : W := 8
-- Reason
def ReasonNone : W := 0
def ReasonRecorded : W := 1
def ReasonNotFound : W := 2
def ReasonStillOpen : W := 3
def ReasonNotOpen : W := 4
def ReasonCanceled : W := 5
def ReasonSettled : W := 6
def ReasonTimeout : W := 7
def ReasonExternal : W := 8
def ReasonAmpError : W := 9
def ReasonAmpShares : W := 10
def ReasonType : W := 11
def ReasonAddress : W := 12
def ReasonAmount : W := 13
def ReasonTotalLow : W := 14
def ReasonTotalMismatch : W := 15
def ReasonMppInProgress : W := 16
def ReasonExpiry : W := 17
def ReasonSetExpiry : W := 18
def ReasonWasCanceled : W := 19

/-! ## Data (row.go, events.go, entry.go) -/

structure Key where
  chan : W := 0
  index : W := 0
deriving DecidableEq, Repr

structure Htlc where
  key : Key := {}
  state : W := 0
  mine : Bool := false
  amt : W := 0
  total : W := 0
  expiry : W := 0
  acceptHeight : W := 0
  deadline : W := 0
deriving DecidableEq, Repr

structure Row where
  state : W := 0
  hold : Bool := false
  amp : Bool := false
  blinded : Bool := false
  needsAddr : Bool := false
  hasPreimage : Bool := false
  value : W := 0
  cltvDelta : W := 0
  expiresAt : W := 0
  forceExpiry : Bool := false
  setSettle : W := 0
  isPartial : Bool := false
  htlcs : List Htlc := []
deriving DecidableEq, Repr

structure Request where
  op : W := 0
  key : Key := {}
  sub : W := 0
  source : W := 0
  force : Bool := false
  paid : Bool := false
  due : Bool := false
deriving DecidableEq, Repr

structure Decision where
  act : W := 0
  why : W := 0
deriving DecidableEq, Repr

structure Hold where
  key : Key := {}
  acceptHeight : W := 0
  deadline : W := 0
deriving DecidableEq, Repr

structure Waiter where
  key : Key := {}
  sub : W := 0
deriving DecidableEq, Repr

structure Entry where
  state : W := 0
  expiresAt : W := 0
  forceExpiry : Bool := false
  minExpiry : W := 0
  memory : Bool := false
  unpaid : Bool := false
  stale : Bool := false
  retryAt : W := 0
  fails : W := 0
  cause : W := 0
  fresh : Bool := false
  doubt : Bool := false
  told : W := 0
  toldSet : W := 0
  holds : List Hold := []
  waiters : List Waiter := []
  pending : List Key := []
deriving DecidableEq, Repr

structure Env where
  retryMin : W := 0
  retryMax : W := 0
  collect : Bool := false
deriving DecidableEq, Repr

inductive Event where
  | nil
  | start (req : Request)
  | tick (now height : W)
  | unsubscribe (sub : W)
  | loaded (res : W) (row : Row) (now : W)
  | evaluated (row : Row) (why : W)
  | added (res : W) (row : Row) (now : W)
  | wrote (res : W) (row : Row) (done : Decision) (now : W)
  | removed (res : W) (now : W)
deriving DecidableEq, Repr

inductive Effect where
  | load
  | evaluate (req : Request)
  | addRow (req : Request)
  | write (req : Request)
  | remove
  | keepSet
  | dropSet
  | settleHtlc (key : Key) (sub : W)
  | failHtlc (key : Key) (sub acceptHeight why : W)
  | tellAdded
  | tellState
  | tellSets (after : W)
  | collectRow
  | reply (kind why : W)
deriving DecidableEq, Repr

inductive State where
  | idle (inv : Entry)
  | loading (inv : Entry) (req : Request)
  | evaluating (inv : Entry) (req : Request)
  | adding (inv : Entry) (req : Request) (why : W)
  | writing (inv : Entry) (req : Request)
  | removing (inv : Entry) (req : Request) (kind why : W)
deriving DecidableEq, Repr

/-- What `ProcessEvent` returns: the next state and the outbox. `none` stands
for `ErrUnexpected`, the only error that it returns. -/
abbrev Step := State × List Effect

/-! ## Rows (row.go) -/

def releasedState (s : W) : Bool := s == HtlcPending || s == HtlcSettled

def disclosedState (s : W) : Bool := releasedState s || s == HtlcLost

/-- `(*Row).Find`. -/
def find (htlcs : List Htlc) (key : Key) : Option Htlc :=
  htlcs.find? (fun h => h.key == key)

/-- One round of the loop in `(*Row).MinExpiry`. -/
def lowExpiry (low : W) (h : Htlc) : W :=
  if h.state != HtlcAccepted then low
  else if low == 0 || h.expiry < low then h.expiry else low

/-- `(*Row).MinExpiry`. -/
def minExpiryOf (htlcs : List Htlc) : W := htlcs.foldl lowExpiry 0

/-- `(*Row).Disclosed`. -/
def disclosed (htlcs : List Htlc) : Bool := htlcs.any (fun h => disclosedState h.state)

def holdsAny (htlcs : List Htlc) : Bool := htlcs.any (fun h => h.state == HtlcAccepted)

/-- `Request.own`. -/
def Request.own (r : Request) : Bool := r.due || r.op == OpTimeout || r.op == OpRefresh

/-! ## The entry (entry.go) -/

namespace Entry

/-- `Entry.Idle`. -/
def quiet (e : Entry) : Bool :=
  if e.stale || e.memory then false
  else if e.state == InvoiceOpen || e.state == InvoiceAccepted then false
  else e.holds.length == 0 && e.pending.length == 0

def heightBound (e : Entry) : Bool := e.state == InvoiceAccepted && !e.stale

def expires (e : Entry) : Bool :=
  if e.memory || e.expiresAt == 0 then false
  else e.state == InvoiceOpen || e.state == InvoiceAccepted && e.forceExpiry

/-- One round of the loop in `Entry.NextWake`. -/
def lowDeadline (next : W) (h : Hold) : W :=
  if next == 0 || h.deadline < next then h.deadline else next

def nextWake (e : Entry) : W :=
  if e.stale then e.retryAt
  else
    let next := if e.expires then e.expiresAt else 0
    if e.state == InvoiceOpen then e.holds.foldl lowDeadline next else next

/-- The part of `Entry.due` after the loop over the holds. -/
def dueInvoice (e : Entry) (now height : W) : Request :=
  if e.expires && now >= e.expiresAt then
    { op := OpCancel, force := e.forceExpiry, due := true }
  else if e.state == InvoiceAccepted && height >= e.minExpiry then
    { op := OpCancel, force := true, due := true }
  else {}

def due (e : Entry) (now height : W) : Request :=
  if e.stale then (if now >= e.retryAt then { op := OpRefresh } else {})
  else if e.state == InvoiceOpen then
    match e.holds.find? (fun h => decide (now >= h.deadline)) with
    | some h => { op := OpTimeout, key := h.key }
    | none => e.dueInvoice now height
  else e.dueInvoice now height

def hasHold (holds : List Hold) (key : Key) : Bool := holds.any (fun h => h.key == key)

def hasWaiter (waiters : List Waiter) (w : Waiter) : Bool := waiters.any (fun h => h == w)

def hold (e : Entry) (h : Hold) : Entry :=
  if hasHold e.holds h.key then e else { e with holds := e.holds ++ [h] }

def attach (e : Entry) (h : Htlc) (sub : W) : Entry :=
  let e := e.hold { key := h.key, acceptHeight := h.acceptHeight, deadline := h.deadline }
  let w : Waiter := { key := h.key, sub }
  if sub == 0 || hasWaiter e.waiters w then e
  else { e with waiters := e.waiters ++ [w] }

def detach (e : Entry) (sub : W) : Entry :=
  { e with waiters := e.waiters.filter (fun w => w.sub != sub) }

def unsure (e : Entry) (req : Request) : Entry :=
  if req.op != OpPay then e else e.hold { key := req.key }

/-- The loop of `Entry.failed`: it doubles the delay up to `fuel` times. -/
def backoff (retryMax : W) : Nat → W → W
  | 0, delay => delay
  | n + 1, delay => if delay < retryMax then backoff retryMax n (2 * delay) else delay

def retryDelay (env : Env) (fails : W) : W :=
  let delay := backoff env.retryMax fails.toNat env.retryMin
  if delay > env.retryMax then env.retryMax else delay

def failed (e : Entry) (now : W) (env : Env) : Entry :=
  { e with stale := true, retryAt := now + retryDelay env e.fails, fails := e.fails + 1 }

/-- The waiters of an HTLC. -/
def waitersOf (waiters : List Waiter) (key : Key) : List Waiter :=
  waiters.filter (fun w => w.key == key)

def failWaiters (h : Hold) (waiters : List Waiter) (why : W) : List Effect :=
  (waitersOf waiters h.key).map (fun w => .failHtlc h.key w.sub h.acceptHeight why)

def settleWaiters (h : Hold) (waiters : List Waiter) : List Effect :=
  (waitersOf waiters h.key).map (fun w => .settleHtlc h.key w.sub)

/-- What a row says about one hold: the hold that stays, the waiters that stay,
and the effects. One round of the loop in `Entry.resolve`. -/
def resolveHold (r : Row) (cause : W) (waiters : List Waiter) (h : Hold) :
    List Hold × List Waiter × List Effect :=
  match find r.htlcs h.key with
  | some rec =>
      if rec.state == HtlcAccepted then
        ([{ h with acceptHeight := rec.acceptHeight, deadline := rec.deadline }],
          waitersOf waiters h.key, [])
      else if releasedState rec.state then ([], [], settleWaiters h waiters)
      else ([], [], failWaiters h waiters cause)
  | none =>
      if r.isPartial then ([h], waitersOf waiters h.key, [])
      else ([], [], failWaiters h waiters ReasonNotFound)

def resolve (e : Entry) (r : Row) (cause : W) : Entry × List Effect :=
  let parts := e.holds.map (resolveHold r cause e.waiters)
  ({ e with holds := parts.flatMap (·.1), waiters := parts.flatMap (·.2.1) },
    parts.flatMap (·.2.2))

def pendingOf (htlcs : List Htlc) : List Key :=
  (htlcs.filter (fun h => h.state == HtlcPending)).map (·.key)

/-- What `Entry.tell` does once the clients know of the invoice. -/
def tellState (e : Entry) (r : Row) (env : Env) : Entry × List Effect :=
  if r.state != e.told then
    ({ e with told := r.state },
      .tellState ::
        (if r.state == InvoiceCanceled && env.collect && !disclosed r.htlcs
          then [.collectRow] else []))
  else (e, [])

def tellSets (e : Entry) (r : Row) : Entry × List Effect :=
  if r.setSettle > e.toldSet then
    ({ e with toldSet := r.setSettle }, [.tellSets e.toldSet])
  else (e, [])

def tellFresh (e : Entry) : Entry × List Effect :=
  if e.fresh then ({ e with fresh := false, told := InvoiceOpen }, [.tellAdded]) else (e, [])

/-- `Entry.tell`, without the effects that it appends to. -/
def tell (e : Entry) (r : Row) (env : Env) : Entry × List Effect :=
  if e.told == 0 && !e.fresh then
    ({ e with told := r.state, toldSet := r.setSettle }, [])
  else
    let a := e.tellFresh
    let b := a.1.tellState r env
    let c := b.1.tellSets r
    (c.1, a.2 ++ b.2 ++ c.2)

/-- The fields that `Entry.publish` copies from the row. -/
def copyRow (e : Entry) (r : Row) : Entry :=
  let e := { e with state := r.state, expiresAt := r.expiresAt, forceExpiry := r.forceExpiry }
  if r.isPartial then e
  else { e with minExpiry := minExpiryOf r.htlcs, pending := pendingOf r.htlcs }

def publish (e : Entry) (r : Row) (cause : W) (env : Env) : Entry × List Effect :=
  let a := e.resolve r cause
  let e := a.1.copyRow r
  if e.memory then (e, a.2)
  else
    let b := e.tell r env
    (b.1, a.2 ++ b.2)

def goneEffects (e : Entry) : List Effect :=
  e.holds.flatMap (fun h => failWaiters h e.waiters ReasonNotFound)

def gone (e : Entry) : Entry × List Effect := ({}, e.goneEffects)

end Entry

/-! ## The states (states.go) -/

def issue (e : Entry) (req : Request) (effs : List Effect) : Step :=
  if req.op == OpAdd then (.adding e req 0, effs ++ [.addRow req])
  else (.writing e req, effs ++ [.write req])

def reply (e : Entry) (req : Request) (effs : List Effect) (kind why : W) : Step :=
  (.idle e, if !req.own then effs ++ [.reply kind why] else effs)

def answer (e : Entry) (req : Request) (effs : List Effect) (h : Htlc) : Step :=
  if h.state == HtlcAccepted then reply (e.attach h req.sub) req effs ReplyHeld ReasonNone
  else if releasedState h.state then reply e req effs ReplySettle ReasonNone
  else reply e req effs ReplyFail ReasonRecorded

def without (e : Entry) (req : Request) (effs : List Effect) : Step :=
  if req.op == OpAdd || req.op == OpPay && req.source == SourceSpontaneous then
    (.adding e req 0, effs ++ [.addRow req])
  else if req.op == OpLook then reply e req effs ReplyMissing ReasonNone
  else if req.op == OpPay then reply e req effs ReplyFail ReasonNotFound
  else if req.op == OpExpire then reply e req effs ReplyDone ReasonNone
  else reply e req effs ReplyRefused ReasonNotFound

def begin_ (e : Entry) (req : Request) : Step :=
  if e.stale || e.memory || req.source == SourceRebuilt || req.op == OpLook
      || req.op == OpRefresh then (.loading e req, [.load])
  else if req.source == SourceSpontaneous && e.state == 0 then without e req []
  else issue e req []

def conclude (e : Entry) (req : Request) (effs : List Effect) (r : Row) (why : W) : Step :=
  let h := find r.htlcs req.key
  if req.op == OpPay then
    match h with
    | some h => answer e req effs h
    | none => reply e req effs ReplyFail why
  else if req.op == OpExpire then
    if h.any (fun h => releasedState h.state) then reply e req effs ReplySettle ReasonNone
    else reply e req effs ReplyDone ReasonNone
  else if req.op == OpSettle then
    if why != ReasonNone then reply e req effs ReplyRefused why
    else reply e req effs ReplyDone ReasonNone
  else if req.op == OpCancel then
    if why == ReasonSettled then reply e req effs ReplyRefused why
    else reply e req effs ReplyDone ReasonNone
  else reply e req effs ReplyDone ReasonNone

/-- The first part of `(*Loading).found`: the row answers what we did not know. -/
def settleDoubt (inv : Entry) (r : Row) : Entry :=
  let inv := { inv with memory := false, stale := false, fails := 0 }
  let known := inv.doubt && (r.state != InvoiceOpen || r.htlcs.length != 0)
  let inv := if known then { inv with fresh := false, unpaid := false } else inv
  { inv with doubt := false }

def dropEff (memory : Bool) : List Effect := if memory then [.dropSet] else []

/-- The part of `(*Loading).found` that publishes the row. -/
def foundRow (inv : Entry) (memory : Bool) (r : Row) (env : Env) : Entry × List Effect :=
  let cause := if inv.cause == ReasonNone then ReasonCanceled else inv.cause
  let p := { inv with unpaid := false, cause := ReasonNone }.publish r cause env
  (p.1, dropEff memory ++ p.2)

def found (inv0 : Entry) (req : Request) (r : Row) (env : Env) : Step :=
  let inv := settleDoubt inv0 r
  if inv.unpaid && r.htlcs.length == 0 then (.removing inv req 0 0, [.remove])
  else
    let p := foundRow inv inv0.memory r env
    let effs := p.2
    if req.own then reply p.1 req effs ReplyDone ReasonNone
    else if req.op == OpLook then
      match find r.htlcs req.key with
      | some h => answer p.1 req effs h
      | none => reply p.1 req effs ReplyFresh ReasonNone
    else issue p.1 req effs

def missing (inv : Entry) (req : Request) (set : Row) : Step :=
  if !inv.memory then
    if req.op == OpPay && req.source == SourceRebuilt then
      (.evaluating {} req, inv.goneEffects ++ [.evaluate req])
    else without {} req inv.goneEffects
  else
    let inv := { inv with stale := false, fails := 0, cause := ReasonNone, fresh := false }
    if req.op == OpRefresh then reply inv req [] ReplyDone ReasonNone
    else if req.op == OpAdd then reply inv req [] ReplyRefused ReasonRecorded
    else if req.op == OpLook then
      match find set.htlcs req.key with
      | some h => answer inv req [] h
      | none => reply inv req [] ReplyFresh ReasonNone
    else (.evaluating inv req, [.evaluate req])

def onIdle (inv : Entry) : Event → Option Step
  | .start req => some (begin_ inv req)
  | .tick now height =>
      let req := inv.due now height
      if req.op == OpNone then some (.idle inv, []) else some (begin_ inv req)
  | .unsubscribe sub => some (.idle (inv.detach sub), [])
  | _ => none

def onLoading (inv : Entry) (req : Request) (env : Env) : Event → Option Step
  | .loaded res row now =>
      if res == ResultOk then some (found inv req row env)
      else if res == ResultMissing then some (missing inv req row)
      else some (reply (inv.failed now env) req [] ReplyError ReasonNone)
  | _ => none

def onEvaluating (inv : Entry) (req : Request) (env : Env) : Event → Option Step
  | .evaluated row why =>
      if row.state != InvoiceOpen then some (.adding inv req why, [.addRow req])
      else
        let p := { inv with memory := true }.publish row why env
        if holdsAny row.htlcs then some (conclude p.1 req (p.2 ++ [.keepSet]) row why)
        else some (conclude {} req (p.2 ++ dropEff inv.memory) row why)
  | _ => none

def onAdding (inv : Entry) (req : Request) (why0 : W) (env : Env) : Event → Option Step
  | .added res row now =>
      let spontaneous := req.op == OpPay && req.source == SourceSpontaneous
      if res == ResultOk && spontaneous then
        some (issue { inv with fresh := true, unpaid := true } req [])
      else if res == ResultOk then
        let p := { inv with memory := false, fresh := true }.publish row why0 env
        let effs := dropEff inv.memory ++ p.2
        some (conclude p.1 req effs row why0)
      else if res != ResultUnknown then
        let inv' := if inv.memory then {} else inv
        let effs := if inv.memory then inv.goneEffects ++ [.dropSet] else []
        if req.op == OpPay then some (reply inv' req effs ReplyFail ReasonNotFound)
        else some (reply inv' req effs ReplyRefused ReasonRecorded)
      else
        let inv :=
          if inv.told != InvoiceOpen then
            { inv with fresh := true, unpaid := spontaneous,
                       doubt := req.op == OpAdd || spontaneous }
          else inv
        some (reply (inv.failed now env) req [] ReplyError ReasonNone)
  | _ => none

def onWriting (inv : Entry) (req : Request) (env : Env) : Event → Option Step
  | .wrote res row done now =>
      if res == ResultOk then
        if inv.unpaid && (find row.htlcs req.key).isNone then
          some (.removing inv req ReplyFail done.why, [.remove])
        else
          let p := { inv with unpaid := false }.publish row done.why env
          let again := p.1.due now (~~~0) == req
          let inv := if done.act == ActNone && again then p.1.failed now env else p.1
          some (conclude inv req p.2 row done.why)
      else if inv.unpaid then
        if res == ResultMissing then
          some (.removing inv req ReplyFail ReasonNotFound, [.remove])
        else some (.removing inv req ReplyError ReasonNone, [.remove])
      else
        let inv :=
          if res == ResultUnknown || req.own then
            ({ inv with cause := done.why }.unsure req).failed now env
          else inv
        if res == ResultMissing then some (without inv req [])
        else some (reply inv req [] ReplyError ReasonNone)
  | _ => none

def onRemoving (inv : Entry) (req : Request) (kind why : W) (env : Env) :
    Event → Option Step
  | .removed res now =>
      if res != ResultOk then some (reply (inv.failed now env) req [] ReplyError ReasonNone)
      else if kind != 0 then some (reply {} req inv.goneEffects kind why)
      else some (without {} req inv.goneEffects)
  | _ => none

/-- `ProcessEvent` of every state: the transition function. -/
def step (env : Env) : State → Event → Option Step
  | .idle inv, ev => onIdle inv ev
  | .loading inv req, ev => onLoading inv req env ev
  | .evaluating inv req, ev => onEvaluating inv req env ev
  | .adding inv req why, ev => onAdding inv req why env ev
  | .writing inv req, ev => onWriting inv req env ev
  | .removing inv req kind why, ev => onRemoving inv req kind why env ev

end InvFsm
