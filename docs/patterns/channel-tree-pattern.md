# Channel Tree Pattern

> **Status:** Implemented

## Overview

Mumble organizes voice channels in a hierarchical tree structure. Every server has a single root channel (ID 0) from which all other channels descend. The tree governs navigation, ACL inheritance, and audio routing for linked channels.

## Root Channel ID 0 — DO NOT CHANGE

**The root channel must always have ID 0.** This is required by the Mumble protocol. Mumble clients will not work correctly if the root channel has any other ID.

- **Database**: [Root initialization](../../internal/channel/manager.go) inserts ID `0` explicitly or migrates a legacy root in one transaction, including children, ACLs, groups and links. A slot belonging to another instance (including a tombstone) stops startup instead of overwriting history.
- **Wire protocol**: Native creation omits `channel_id`; updates and snapshots addressing root send explicit `channel_id=0`. Root snapshots omit `parent`; an explicit `parent=0` in an update means move to root. Metadata deltas distinguish absent values from an empty description, position `0`, or an unlimited user count of `0`.
- **Ancestor walks**: root reports `parent_id = 0`, and so does every direct child of root, so a walk up the tree must terminate on the *node* (`id == 0`) and not on the parent value. Terminating on the parent value drops root from the chain, which silently disables root's ACLs for every other channel.
- **Handlers**: ACL, VoiceTarget, and PermissionQuery treat `channel_id` 0 as the root channel (never map 0 to another channel). Users can be in channel 0; voice targets can include root and its linked channels.

## Data Model

`pkg/mumble.Channel` carries only the channel's own attributes; the tree structure lives in `channel.Manager` (`internal/channel/manager.go`), which wraps each channel in a node holding its children.

```go
type Channel struct {
    ID          uint32
    ParentID    uint32
    Name        string
    Description string
    Position    int32
    MaxUsers    uint32
    IsTemporary bool
    Links       []uint32
    InheritACL  bool // false = do not take the parent's ACLs
}
```

Membership is deliberately not part of the channel: users belong to `user.Manager` and are found by channel through `SnapshotByChannel` / `SessionIDsInChannel`, and ACL entries and groups are read from the database by the ACL evaluator. Keeping one owner per piece of state is what lets the audio path take a read lock on the tree without touching user state.

## Tree Operations

### Channel Creation and Removal

[Core mutation handling](../../internal/mumble/channel_mutation.go) serializes changes with movement, connection cleanup and initial channel snapshots. Creation checks the parent, sibling names, count and depth; native clients also need `MakeChannel` or `MakeTempChannel`. Permanent mutations commit to SQLite before publishing. Temporary channels live only in Core memory; the allocator still reserves the ID durably. A stable, authenticated native creator moves into the new node and holds runtime `Write|Traverse` there, not on root or other channels. REST cannot create temporary channels or convert existing channel types.

Explicit removal rejects root and channels with children. After a successful removal, users move to the old parent and listeners and reciprocal links are removed before `ChannelRemove` is sent. Moves and disconnects check the old temporary channel for emptiness after changing membership; listeners are not occupants. Automatic removal emits the same ordered event sequence. Temporary nodes, their owner grants and links to them never return after a Core restart. If a legacy permanent descendant relies on a persisted temporary ancestor, startup refuses to change ACL inheritance implicitly; back up and move that descendant offline before retrying.

### Moving Channels

Native updates with a different parent require source `Write` and destination `MakeChannel` or `MakeTempChannel`, as appropriate. Core rejects root moves, cycles, temporary parents, duplicate sibling names and moves that exceed the depth limit anywhere in the subtree. Metadata and links in the same update commit with the move; REST exposes no move field.

### Channel Linking

Linked channels share audio — users in one linked channel hear users in all linked channels.

1. Validate permissions (`LinkChannel` on both channels).
2. Links are bidirectional — if A links to B, B also links to A.
3. Broadcast updated `ChannelState` with link information.

### Channel Listeners

Users can listen to a channel without being present in it:

1. Validate permissions (`Listen` on the target channel).
2. Add user to the channel's `Listeners` map.
3. Audio from the listened channel is forwarded to the listener.
4. Listener counts are limited per channel and per user (configurable).

## Tree Traversal

Several operations require tree traversal:

- **ACL evaluation** — `AncestorChain` returns the chain target-first, root-last; the evaluator then accumulates entries in the opposite order so the closest channel wins.
- **Tree-wide text messages** — Broadcast to a channel and all descendants.
- **State synchronization** — Send channels depth-first during client sync. `GetTree` walks from root so a parent is always announced before its children, which clients depend on: Mumla's protocol library resolves a `ChannelState`'s parent as it arrives and dereferences it without a null check (`humla ModelHandler.messageChannelState`), so an out-of-order announcement, or a root that claims `parent = 0`, drops the connection mid-sync.
- **Temporary channel cleanup** — Recheck the old channel after membership changes; temporary parents are forbidden.

## Constraints

| Constraint | Configuration Key | Default |
|------------|-------------------|---------|
| Max nesting depth | `channelnestinglimit` | 10 |
| Max total channels | `channelcountlimit` | 1000 |
| Channel name regex | `channelname` | (any) |
| Max users per channel | Per-channel `MaxUsers` | 0 (unlimited) |
| Listeners per channel | `listenersperchannel` | — |
| Listeners per user | `listenersperuser` | — |

## Concurrency

The channel tree is read-heavy (audio routing checks links on every voice packet) and write-light (channels change infrequently). An `RWMutex` protects the tree, with audio routing holding a read lock and mutations (create/remove/move) holding a write lock. `Update` rewrites stored channels in place under that lock, so every accessor returns a copy rather than a pointer into the tree — see [concurrent-state-pattern.md](concurrent-state-pattern.md).

## Reference

- Murmur: `Channel` class in `research/mumble/src/Channel.h`
- gumble: `Channel` struct in `research/gumble/gumble/channel.go`
