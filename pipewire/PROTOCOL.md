# PipeWire native protocol notes for a video consumer

This was extracted from the PipeWire 1.0.5 source (there is no written
spec) and is what package pipewire follows. Citations are to files in
that source tree.

Source tree: PipeWire 1.0.5. All paths below are relative to it.
All multi-byte integers are host (little-endian on x86_64/arm64) order; PipeWire
just memcpy's C structs and POD words. Sizes are for 64-bit Linux.

Abbreviations used in citations:

* `conn.c` = `src/modules/module-protocol-native/connection.c`
* `pn.c` = `src/modules/module-protocol-native/protocol-native.c` (core/registry/client marshal)
* `mpn.c` = `src/modules/module-protocol-native.c` (dispatch, footers glue)
* `cn-pn.c` = `src/modules/module-client-node/protocol-native.c` (ClientNode marshal)
* `cn.c` = `src/modules/module-client-node/client-node.c` (server side of ClientNode)
* `rn.c` = `src/modules/module-client-node/remote-node.c` (libpipewire client side of ClientNode)
* `cn.h` = `src/pipewire/extensions/client-node.h`

Test vectors marked "(gcc)" were produced by compiling a small C program against
the real `spa/pod/builder.h` from this tree , so they are
the exact bytes libpipewire would emit.

---

## 0. Summary of the flow

Key points (details in later sections):

1. **Every ClientNode event the server sends that "does something" is followed by a
   `Core.ping` addressed to the client-node object id. You must answer each with
   `Core.pong(id, seq)`.** This is how the server learns that an async operation
   (create, port_set_param, port_use_buffers, command, ...) completed. Without pongs
   the node never gets registered (no `transport`), formats never complete, buffers
   never complete, and Start never completes. (`cn.c:482-495` impl_node_sync ->
   `pw_resource_ping`; `src/modules/spa/spa-node.c:111-112` initial sync before
   registering; `src/pipewire/impl-link.c:454-461,473-482` format; `impl-link.c` in
   `do_allocation` (545-665) buffers.) There are no other explicit replies for
   `set_param`, `port_set_param`, `port_use_buffers`, `command`.
2. The server does **not** link nodes by itself. Linking is done either by the session
   manager (WirePlumber on Ubuntu 24.04, reading `node.autoconnect` / `node.target` /
   `target.object`) or explicitly by you via `Core.create_object("link-factory", ...)`.
   The link factory path is fully defined in this tree and does not depend on
   WirePlumber policy (section 7.3).
3. `set_active(true)` is sent by libpipewire **after** receiving `transport`
   (`rn.c:225-226`).
4. You do not have to advertise `Buffers` or `Meta` params at all. If your port has
   none, the producer's params are used unchanged (`src/pipewire/buffers.c:181-186`),
   which gives you all of Mutter's metas (Header, VideoCrop, VideoDamage, Cursor...).
5. Received buffers do not carry `MemFd` directly: data entries come as type
   `SPA_DATA_MemId` (4) whose `data` field is a mem id announced earlier by
   `Core.add_mem` (`cn.c:855-874`, `rn.c:689-705`).
6. Data path for a sink: wake on the `transport` readfd, read the shared
   `spa_io_buffers` (from `port_set_io`), consume `buffer_id` if `status==HAVE_DATA`,
   write `status=NEED_DATA`, then for every peer activation received via
   `set_activation` (the driver, in practice) atomically decrement
   `state[0].pending` and, if it reached 0, mark it TRIGGERED and write 1 to its
   eventfd (`src/pipewire/impl-node.c:1161-1182,1210-1273`). You do **not** write the
   transport writefd as a non-driving follower (`rn.c:1176-1188`).
7. The producer recycles the buffer it gave you at the start of its **next** cycle
   regardless of what you write (section 6.6). Copy or finish reading before that.

Server event order for a fresh consumer (details in 4.13):

```
C->S  Core.hello(4), Client.update_properties, Core.create_object(client-node,...,new_id=2),
      ClientNode.update, ClientNode.port_update
S->C  Core.info, Client.info (id 1), Core.ping(id=2)          -> reply Core.pong(2, seq)
S->C  Core.add_mem(our activation), Core.bound_props(2, node_global_id, props),
      ClientNode.transport, ClientNode.set_activation(self) (twice, see 6.5),
      ClientNode.set_io(Position), ClientNode.set_io(Clock)
C->S  ClientNode.set_active(true)    [libpipewire does this on transport]
      ... link is created (WirePlumber or link-factory) ...
S->C  ClientNode.port_set_mix_info(in, 0, mix_id, peer_port_id)
S->C  add_mem(driver activation), set_activation(self, remove), set_activation(driver)
      set_io(Position -> driver's activation) (when driver changes)
S->C  ClientNode.port_set_param(in, 0, Format, fixated format), Core.ping -> pong
S->C  add_mem(buffer meta/chunk block), add_mem(each MemFd/DmaBuf data fd),
      ClientNode.port_use_buffers(...), Core.ping -> pong
S->C  add_mem(io area), ClientNode.port_set_io(in, 0, mix_id, Buffers, memid, off, 8)
S->C  ClientNode.command(Start), Core.ping -> pong
      data loop runs
```

The exact interleaving of the post-link items depends on the server state machine
(link prepare/negotiate/allocate/activate in `impl-link.c`); handle every event
independently and keyed by ids, as `rn.c` does.

---

## 1. Native protocol framing

### 1.1 Socket

* `AF_UNIX`, `SOCK_STREAM`. Path: `$PIPEWIRE_RUNTIME_DIR` else `$XDG_RUNTIME_DIR`
  else `$USERPROFILE`, joined with `$PIPEWIRE_REMOTE` else `"pipewire-0"`
  (`src/modules/module-protocol-native/local-socket.c:36-40,49-53`,
  `src/pipewire/core.h:45`).

### 1.2 Message header (protocol version 3, 16 bytes)

`conn.c:34-35` (`HDR_SIZE 16`), writer `conn.c:708-713`, reader `conn.c:508-531`.

| offset | size | field |
|---|---|---|
| 0 | u32 | object id (destination proxy/resource id) |
| 4 | u32 | `(opcode << 24) \| (payload_size & 0xffffff)` |
| 8 | u32 | seq |
| 12 | u32 | n_fds (number of fds attached to this message) |

* `payload_size` excludes the 16-byte header. Payload follows immediately; it is one
  POD (always a Struct for method/event args), optionally followed by a second POD
  (the footer, 1.4). Next message starts right after `payload_size` bytes
  (`conn.c:543-546`). No extra alignment between messages beyond what the POD
  padding already gives (PODs are 8-byte padded, so in practice messages are 8-aligned).
* Version detection: the server treats the first message `id==0, opcode==1` (hello)
  with `p[3] >= 4` as legacy protocol v0 (8-byte header). Send hello with
  `n_fds = 0` (`conn.c:512-520`).
* seq: sender's per-connection counter, `seq = (seq+1) & 0x3fffffff` after every
  message (`conn.c:731`). The server does not validate client seqs; it records the last
  received seq (`mpn.c:339`). Start at 0 and increment.

### 1.3 File descriptors

* fds are passed with `SCM_RIGHTS`. Sender: all queued fds of the queued bytes are sent
  with `sendmsg`; at most 28 fds per `sendmsg` (`conn.c:32` `MAX_FDS_MSG 28`,
  flush `conn.c:773-822`; when more than 28 are pending it sends only 4 bytes with 28
  fds and loops). So fds are **not** aligned to message boundaries.
* Receiver: keep a FIFO of received fds across `recvmsg` calls (`conn.c:240-251`);
  when a message header says `n_fds = k`, the next `k` fds in the FIFO belong to that
  message (`conn.c:535-547`). Use a control buffer of at least
  `CMSG_SPACE(28*sizeof(int))` per `recvmsg` (`conn.c:205`), and treat `MSG_CTRUNC`
  as fatal (`conn.c:226-227`). The server receives with `MSG_CMSG_CLOEXEC`.
* Inside a POD, an fd is an `Fd` POD (type 18) whose int64 value is the **index**
  into that message's fd array (0-based) (`pn.c:437,441`, `conn.c:80-92`).
  Index `0xffffffff` (`SPA_ID_INVALID`) means "no fd" (`conn.c:85-86`); the server
  produces it when it marshals fd `-1` (`conn.c:108-109` returns `SPA_IDX_INVALID`).
  Compare the low 32 bits.
* The same fd added twice in one message is deduplicated to one index (`conn.c:111-114`).
  Each message carries its own dup (`conn.c:122`), so you own every received fd.

### 1.4 Footer (present in 1.0.5)

* After the main POD, a message may contain a second POD, the footer
  (`conn.c:618-640`, `mpn.c:262-303`). Format:
  `Struct { [Id opcode, Struct { ... }]* }`.
  Only opcode 0 exists: `GENERATION`, body `Struct { Long generation }`
  (`src/modules/module-protocol-native/protocol-footer.h:10-18`,
  `protocol-footer.c:54-90`).
* Server-to-client footers carry the server registry generation; ignore them (parse
  only the first POD of a payload; tolerate trailing bytes).
* Client-to-server footers are optional. If the client never sends one,
  `client->recv_generation` stays 0 and all generation checks are skipped
  (`src/pipewire/impl-core.c:44,99`, `impl-client.c:127`). Omit it.

### 1.5 Object ids

* Client-side ids: `0` = Core proxy, `1` = Client proxy (`src/pipewire/core.h:48`,
  `src/pipewire/client.h:34`, created in that order in `src/pipewire/core.c:345-353`).
  New ids for created objects are chosen by the client.
* Server inserts new ids with `pw_map_insert_at` which requires
  `id == current_size` (append) or reuse of a slot that is occupied by a NULL
  (`src/pipewire/map.h:153-171`). Destroyed resources leave a NULL slot
  (`src/pipewire/resource.c:327`) and the server then sends `Core.remove_id`.
  **Simplest correct rule: allocate ids monotonically starting at 2**, or reuse an id
  only after you received `remove_id` for it.
* Messages addressed by the server to the Client object arrive with id 1. The server
  binds the client object at id 1 when it processes `hello` with version >= 3
  (`impl-core.c:182-186`).

### 1.6 Opcodes

Method opcodes on the wire are the index in the methods struct, where index 0 is the
never-marshaled `add_listener`. Event opcodes start at 0.

Core (`src/pipewire/core.h`): `PW_VERSION_CORE 4` (`:39`).

| Core method | opcode | args (Struct) | marshal |
|---|---|---|---|
| hello | 1 | `Int version` (send 4) | `pn.c:34-45` |
| sync | 2 | `Int id, Int seq` | `pn.c:47-60` |
| pong | 3 | `Int id, Int seq` | `pn.c:62-74` |
| error | 4 | `Int id, Int seq, Int res, String message` | `pn.c:76-90` |
| get_registry | 5 | `Int version, Int new_id` | `pn.c:92-115` |
| create_object | 6 | `String factory, String type, Int version, Struct dict, Int new_id` | `pn.c:241-274` |
| destroy | 7 | `Int id` | `pn.c:276-289` |

Opcodes: `core.h:198-206`.

| Core event | opcode | args (Struct) | marshal (server) |
|---|---|---|---|
| info | 0 | `Int id, Int cookie, String user, String host, String version, String name, Long change_mask, Struct dict` | `pn.c:460-482` |
| done | 1 | `Int id, Int seq` | `pn.c:484-496` |
| ping | 2 | `Int id, Int seq` | `pn.c:498-511` |
| error | 3 | `Int id, Int seq, Int res, String message` | `pn.c:513-527` |
| remove_id | 4 | `Int id` | `pn.c:529-540` |
| bound_id | 5 | `Int id, Int global_id` | `pn.c:542-554` |
| add_mem | 6 | `Int id, Id type, Fd fd, Int flags` | `pn.c:575-589` |
| remove_mem | 7 | `Int id` | `pn.c:591-602` |
| bound_props | 8 | `Int id, Int global_id, Struct dict` | `pn.c:556-573` |

Opcodes: `core.h:85-94`. With Core version >= 4 the server sends `bound_props`
instead of `bound_id` (`src/pipewire/resource.c:205-209`).

* `sync`: libpipewire sends `seq = 0x40000000 | (header_seq & 0x3fffffff)`
  (`pn.c:57`, `spa/include/spa/utils/result.h:25-34`); any int works, `done`
  echoes `(id, seq)` (`impl-core.c:190-196`).
* `ping`: the server's `seq` arg is `0x40000000 | header_seq` of the ping message
  itself (`pn.c:508`); reply `pong(id, seq)` with exactly the same two values
  (`impl-core.c:198-211` looks up resource `id` and emits pong(seq)).
* `error` (C->S): `id` = your object id the error is about; libpipewire uses the
  last received header seq as `seq` (via `pw_proxy_error`). `res` is a negative errno.

Client (`src/pipewire/client.h`): `PW_VERSION_CLIENT 3` (`:30`).

| Client method | opcode | args |
|---|---|---|
| error | 1 | `Int id, Int res, String error` |
| update_properties | 2 | `Struct { Struct dict }` (`pn.c:1659-1672`) |
| get_permissions | 3 | `Int index, Int num` |
| update_permissions | 4 | ... |

Client events: `info` 0, `permissions` 1 (`client.h:57-59`); ignore them.
Opcodes: `client.h:88-93`.

Registry (`core.h:41,424-426,459-462`), `PW_VERSION_REGISTRY 3`:
methods `bind`=1 (`Int id, String type, Int version, Int new_id`, `pn.c:1844-1869`),
`destroy`=2; events `global`=0
(`Int id, Int permissions, String type, Int version, Struct dict`, `pn.c:747-767`),
`global_remove`=1 (`Int id`). You only need the registry to look up port global ids
for the link factory (7.3) or to verify the target node.

### 1.7 spa_dict encoding (core/client/registry/client-node)

`pn.c:117-139`, identical copy in `cn-pn.c:26-48`:

```
Struct {
  Int n_items
  String key_0, String value_0,
  ...
}
```

Values starting with `"pointer:"` are replaced by `""` on both ends. Max 1024 items
on parse (`cn-pn.c:16`). Note: inside ClientNode `update`/`port_update` info
structs, dict items are inlined without the inner Struct (4.4, 4.5).

`create_object` args (gcc, factory "client-node", type "PipeWire:Interface:ClientNode",
version 5, dict {node.name=x}, new_id 2), payload 168 bytes:

```
a0 00 00 00  0e 00 00 00  0c 00 00 00  08 00 00 00   Struct size=160; String size=12
63 6c 69 65  6e 74 2d 6e  6f 64 65 00  00 00 00 00   "client-node\0" + pad
1e 00 00 00  08 00 00 00  50 69 70 65  57 69 72 65   String size=30 "PipeWire:Interface:ClientNode\0"
3a 49 6e 74  65 72 66 61  63 65 3a 43  6c 69 65 6e
74 4e 6f 64  65 00 00 00  04 00 00 00  04 00 00 00   Int
05 00 00 00  00 00 00 00  38 00 00 00  0e 00 00 00   5, pad; Struct (dict) size=56
04 00 00 00  04 00 00 00  01 00 00 00  00 00 00 00   Int 1
0a 00 00 00  08 00 00 00  6e 6f 64 65  2e 6e 61 6d   String "node.name\0"
65 00 00 00  00 00 00 00  02 00 00 00  08 00 00 00   String size=2 "x\0"
78 00 00 00  00 00 00 00  04 00 00 00  04 00 00 00   Int
02 00 00 00  00 00 00 00                             new_id=2
```

hello payload (gcc): `10 00 00 00 0e 00 00 00 04 00 00 00 04 00 00 00 04 00 00 00 00 00 00 00`.

---

## 2. SPA POD encoding

### 2.1 Header and type ids

Every POD: `u32 body_size, u32 type`, then `body_size` bytes, then zero padding to a
multiple of 8 (`spa/include/spa/pod/pod.h:20-33`; padding `spa/include/spa/pod/builder.h:142-147`).
The parser advances by `ROUND_UP(8 + body_size, 8)` and requires every POD to start
8-aligned (`spa/include/spa/pod/parser.h:63-67,103-106`).

`spa/include/spa/utils/type.h:23-88` (values confirmed by gcc):

| type | id | body |
|---|---|---|
| None | 1 | empty (size 0) |
| Bool | 2 | `i32` 0/1 (size 4, padded) (`pod.h:37-41`, `builder.h:214`) |
| Id | 3 | `u32` (size 4) |
| Int | 4 | `i32` (size 4) |
| Long | 5 | `i64` (size 8) |
| Float | 6 | `f32` (size 4) |
| Double | 7 | `f64` (size 8) |
| String | 8 | bytes + NUL, size includes NUL (`builder.h:262-290`) |
| Bytes | 9 | raw bytes (`builder.h:292-302`) |
| Rectangle | 10 | `u32 width, u32 height` (size 8) (`pod.h:81-84`, `spa/include/spa/utils/defs.h:90-93`) |
| Fraction | 11 | `u32 num, u32 denom` (size 8) (`defs.h:108-111`) |
| Bitmap | 12 | u8 array |
| Array | 13 | child header `u32 child_size, u32 child_type`, then packed values (`pod.h:102-110`, `builder.h:359-371`) |
| Struct | 14 | sequence of PODs, each 8-padded (`pod.h:141-144`) |
| Object | 15 | `u32 object_type, u32 object_id`, then props (`pod.h:149-158`) |
| Sequence | 16 | `u32 unit, u32 pad`, then controls (`pod.h:199-216`) |
| Pointer | 17 | `u32 type, u32 pad, u64 ptr` (`pod.h:160-169`) |
| Fd | 18 | `i64` fd index (size 8) (`pod.h:171-174`) |
| Choice | 19 | see 2.3 (`pod.h:120-139`) |
| Pod | 20 | (only used in type info) |

Other type ranges: `SPA_TYPE_EVENT_Node = 0x20002`, `SPA_TYPE_COMMAND_Node = 0x30002`,
`SPA_TYPE_OBJECT_*` from 0x40001 (section 3.1).

Parser strictness to keep in mind (`spa/include/spa/pod/iter.h:126-365`): Bool/Id/Int need
body >= 4, Long/Fd >= 8, String must be non-empty and NUL terminated, Object body >= 8.
Field types must match exactly: the server parses `Id` fields with
`spa_pod_is_id` and `Int` fields with `spa_pod_is_int`; sending Int where Id is
expected fails (`parser.h:271-327`). A Choice of type None wrapping a value is
accepted where a plain value is expected (`parser.h:276-284`). `'s'` (string) also
accepts None (NULL string), `'O'` (PodObject) accepts Object or None,
`'T'` (PodStruct) accepts Struct or None (`parser.h:301-322`).

### 2.2 Padding inside containers

Children of Struct/Object/prop values are each padded to 8 bytes **inside** the
container, and that padding is counted in the container's `body_size`; the
container's own trailing padding is outside it (`builder.h:118-140,158-173,175-195`).
Example: hello `Struct{Int 4}` has Struct body_size 16 (Int pod 12 + 4 pad).

### 2.3 Choice

```
u32 body_size, u32 type=19,
u32 choice_type, u32 choice_flags (0),
u32 child_size, u32 child_type,
child_size bytes * n_values, packed with NO per-value padding,
then pad whole pod to 8
```

`pod.h:120-139`, builder `builder.h:381-392` (values after the first are written
body-only: `builder.h:114-115,182-194`). `n_values = (body_size - 16) / child_size`
(`pod.h:117`).

Choice types (`pod.h:120-126`): None 0 (1 value), Range 1 (default, min, max),
Step 2 (default, min, max, step), Enum 3 (default, alt1, alt2, ...), Flags 4.
For Enum, the first value is the default and is repeated in the list by convention
(`SPA_POD_CHOICE_ENUM_Id(3, BGRx, BGRx, BGRA)`).

### 2.4 Object and Property

```
Object:  u32 body_size, u32 type=15, u32 object_type, u32 object_id, props...
Prop:    u32 key, u32 flags, <value POD header+body>, pad to 8
```

`pod.h:149-158,179-194`, `builder.h:406-428`. Prop flags (`pod.h:182-190`):
READONLY 1, HARDWARE 2, HINT_DICT 4, MANDATORY 8, DONT_FIXATE 16.

`spa_command` / `spa_event` are Objects with no props: object_type
`SPA_TYPE_COMMAND_Node` (0x30002) / `SPA_TYPE_EVENT_Node` (0x20002) and object_id the
command/event id (`spa/include/spa/pod/command.h:20-39`). ClientNode `command` payload
for Start (gcc):

```
10 00 00 00  0e 00 00 00  08 00 00 00  0f 00 00 00   Struct size16; Object size 8
02 00 03 00  02 00 00 00                             type 0x30002, id 2 (Start)
```

`SPA_POD_Pod(NULL)` encodes as a None POD: `00 00 00 00 01 00 00 00` (gcc; inside a
Struct: `08 00 00 00 0e 00 00 00 00 00 00 00 01 00 00 00`).

### 2.5 Example EnumFormat object (gcc)

`spa_pod_builder_add_object(Format, EnumFormat, mediaType=Id video, mediaSubtype=Id raw,
VIDEO_format=Choice Enum Id{BGRx,BGRx,BGRA}, VIDEO_size=Choice Range Rect{1920x1080,1x1,16384x16384},
VIDEO_framerate=Choice Range Fraction{0/1,0/1,1000/1})`, 224 bytes:

```
d8 00 00 00  0f 00 00 00  03 00 04 00  03 00 00 00   Object size 216, type 0x40003, id 3
01 00 00 00  00 00 00 00  04 00 00 00  03 00 00 00   key 1 flags 0, Id
02 00 00 00  00 00 00 00  02 00 00 00  00 00 00 00   video(2) pad; key 2 flags 0
04 00 00 00  03 00 00 00  01 00 00 00  00 00 00 00   Id raw(1) pad
01 00 02 00  00 00 00 00  1c 00 00 00  13 00 00 00   key 0x20001 flags 0; Choice size 28
03 00 00 00  00 00 00 00  04 00 00 00  03 00 00 00   Enum, flags 0, child size 4 type Id
08 00 00 00  08 00 00 00  0c 00 00 00  00 00 00 00   BGRx BGRx BGRA pad
03 00 02 00  00 00 00 00  28 00 00 00  13 00 00 00   key 0x20003; Choice size 40
01 00 00 00  00 00 00 00  08 00 00 00  0a 00 00 00   Range, child size 8 type Rectangle
80 07 00 00  38 04 00 00  01 00 00 00  01 00 00 00   1920x1080, 1x1
00 40 00 00  00 40 00 00  04 00 02 00  00 00 00 00   16384x16384; key 0x20004
28 00 00 00  13 00 00 00  01 00 00 00  00 00 00 00   Choice size 40, Range
08 00 00 00  0b 00 00 00  00 00 00 00  01 00 00 00   child Fraction; 0/1
00 00 00 00  01 00 00 00  e8 03 00 00  01 00 00 00   0/1, 1000/1
```

Meta(VideoDamage, size Range{256,16,256}) object (gcc, 88 bytes):

```
50 00 00 00  0f 00 00 00  05 00 04 00  06 00 00 00
01 00 00 00  00 00 00 00  04 00 00 00  03 00 00 00
03 00 00 00  00 00 00 00  02 00 00 00  00 00 00 00
1c 00 00 00  13 00 00 00  01 00 00 00  00 00 00 00
04 00 00 00  04 00 00 00  00 01 00 00  10 00 00 00
00 01 00 00  00 00 00 00
```

### 2.6 Received Format: fixation

The Format you receive is the result of `spa_pod_filter` + `spa_pod_fixate`
(`src/pipewire/impl-link.c:357-365`). Fixation keeps Choice wrappers but sets their
type to None (`iter.h:411-421`), so a property value may be either a plain POD or a
`Choice(None, ...)` whose first value is the chosen one. Handle both.

### 2.7 Filtering semantics that matter for negotiation

`spa/include/spa/pod/filter.h:324-377`: props present on only one side are copied
through unless flagged MANDATORY (then the filter fails). Mutter's DMA-BUF EnumFormat
entries carry a `modifier` prop with MANDATORY (believed, see 8); your EnumFormat
without `modifier` therefore fails against those and matches only Mutter's non-modifier
(SHM) entry. Range checks use `spa_pod_compare_value`: Rectangle is "less" if either
dimension is smaller (`spa/include/spa/pod/compare.h:48-58`), Fraction compares
`n1*d2` vs `n2*d1` (`compare.h:59-69`). Include `0/1` in your framerate range: screen
casts typically advertise variable framerate `0/1`.

---

## 3. Numeric ids

All values confirmed by compiling against this tree (gcc).

### 3.1 Object types (`spa/include/spa/utils/type.h:68-81`)

| | value |
|---|---|
| SPA_TYPE_OBJECT_PropInfo | 0x40001 |
| SPA_TYPE_OBJECT_Props | 0x40002 |
| SPA_TYPE_OBJECT_Format | 0x40003 |
| SPA_TYPE_OBJECT_ParamBuffers | 0x40004 |
| SPA_TYPE_OBJECT_ParamMeta | 0x40005 |
| SPA_TYPE_OBJECT_ParamIO | 0x40006 |
| SPA_TYPE_OBJECT_ParamProfile | 0x40007 |
| SPA_TYPE_OBJECT_ParamPortConfig | 0x40008 |
| SPA_TYPE_OBJECT_ParamRoute | 0x40009 |
| SPA_TYPE_OBJECT_Profiler | 0x4000a |
| SPA_TYPE_OBJECT_ParamLatency | 0x4000b |
| SPA_TYPE_OBJECT_ParamProcessLatency | 0x4000c |
| SPA_TYPE_OBJECT_ParamTag | 0x4000d |
| SPA_TYPE_EVENT_Node | 0x20002 |
| SPA_TYPE_COMMAND_Node | 0x30002 |

### 3.2 Param ids (`spa/include/spa/param/param.h:24-43`)

Invalid 0, PropInfo 1, Props 2, **EnumFormat 3, Format 4, Buffers 5, Meta 6, IO 7**,
EnumProfile 8, Profile 9, EnumPortConfig 10, PortConfig 11, EnumRoute 12, Route 13,
Control 14, Latency 15, ProcessLatency 16, Tag 17.

Param info flags (`param.h:48-52`): SERIAL 1, READ 2, WRITE 4, READWRITE 6.

### 3.3 Format keys (`spa/include/spa/param/format.h:85-135`)

mediaType 1, mediaSubtype 2, VIDEO_format 0x20001, VIDEO_modifier 0x20002 (Long),
VIDEO_size 0x20003 (Rectangle), VIDEO_framerate 0x20004 (Fraction),
VIDEO_maxFramerate 0x20005 (Fraction), VIDEO_views 0x20006, VIDEO_interlaceMode 0x20007,
VIDEO_pixelAspectRatio 0x20008, VIDEO_multiviewMode 0x20009, VIDEO_multiviewFlags 0x2000a,
VIDEO_chromaSite 0x2000b, VIDEO_colorRange 0x2000c, VIDEO_colorMatrix 0x2000d,
VIDEO_transferFunction 0x2000e, VIDEO_colorPrimaries 0x2000f.

Media type (`format.h:20-28`): unknown 0, audio 1, **video 2**, image 3, binary 4,
stream 5, application 6. Media subtype (`format.h:31-81`): unknown 0, **raw 1**,
dsp 2, ...; video encoded from 0x20001 (h264 0x20001, mjpg 0x20002).

### 3.4 Video formats (`spa/include/spa/param/video/raw.h:36-56`)

UNKNOWN 0, ENCODED 1, I420 2, YV12 3, YUY2 4, UYVY 5, AYUV 6,
**RGBx 7, BGRx 8, xRGB 9, xBGR 10, RGBA 11, BGRA 12**, ARGB 13, ABGR 14, RGB 15,
BGR 16, NV12 23. Names are memory byte order (BGRx = bytes B,G,R,x; i.e. little-endian
`0xXXRRGGBB` words), GStreamer convention.

### 3.5 Buffers / Meta / IO param keys (`spa/include/spa/param/buffers.h:20-42`)

ParamBuffers: buffers 1 (Int), blocks 2 (Int), size 3 (Int), stride 4 (Int),
align 5 (Int), dataType 6 (Int bitmask of `1<<spa_data_type`).
ParamMeta: type 1 (Id), size 2 (Int). ParamIO: id 1 (Id), size 2 (Int).

### 3.6 Meta types (`spa/include/spa/buffer/meta.h:20-33`)

Invalid 0, **Header 1, VideoCrop 2, VideoDamage 3**, Bitmap 4, **Cursor 5**,
Control 6, Busy 7, VideoTransform 8.

Layouts (gcc offsets):

* `spa_meta_header` (32 bytes, `meta.h:62-75`): `u32 flags @0, u32 offset @4,
  i64 pts @8 (ns), i64 dts_offset @16, u64 seq @24`. Flags: DISCONT 1, CORRUPTED 2,
  MARKER 4, HEADER 8, GAP 16, DELTA_UNIT 32.
* `spa_meta_region` (16 bytes, `meta.h:78-80`, `defs.h:96-105`):
  `i32 x, i32 y, u32 width, u32 height`. VideoCrop = one region.
  VideoDamage = array of regions filling the meta size; the list ends at the first
  entry with width==0 or height==0, or at the end of the meta (`meta.h:24,82-91`).
* `spa_meta_cursor` (28 bytes, `meta.h:121-132`): `u32 id @0` (0 = no cursor info),
  `u32 flags @4, i32 pos.x @8, i32 pos.y @12, i32 hotspot.x @16, i32 hotspot.y @20,
  u32 bitmap_offset @24` (0 = no new bitmap; else a `spa_meta_bitmap` at
  cursor+bitmap_offset).
* `spa_meta_bitmap` (20 bytes, `meta.h:102-112`): `u32 format @0` (spa_video_format;
  0 = no new bitmap), `u32 width @4, u32 height @8, i32 stride @12, u32 offset @16`
  (pixels at bitmap+offset; offset 0 = invisible).
* `spa_meta_busy` (`meta.h:140-143`): `u32 flags, u32 count`.

### 3.7 Data types and flags (`spa/include/spa/buffer/buffer.h:26-77`)

Invalid 0, **MemPtr 1, MemFd 2, DmaBuf 3, MemId 4**.
Data flags: READABLE 1, WRITABLE 2, DYNAMIC 4, MAPPABLE 8.
`spa_chunk` (16 bytes, `buffer.h:38-51`): `u32 offset @0` (take modulo maxsize),
`u32 size @4` (clamp to maxsize), `i32 stride @8`, `i32 flags @12`
(CORRUPTED 1, EMPTY 2).

### 3.8 IO types and status (`spa/include/spa/node/io.h:31-83`)

IO ids: Invalid 0, **Buffers 1**, Range 2, Clock 3, Latency 4, Control 5, Notify 6,
Position 7, RateMatch 8, Memory 9.

`spa_io_buffers` (8 bytes): `i32 status @0, u32 buffer_id @4`. Init:
`{OK, 0xffffffff}`. Status: OK 0, **NEED_DATA 1, HAVE_DATA 2**, STOPPED 4, DRAINED 8.

### 3.9 Commands, node/port flags

Node commands (`spa/include/spa/node/command.h:20-38`): Suspend 0, **Pause 1, Start 2**,
Enable 3, Disable 4, Flush 5, Drain 6, Marker 7, ParamBegin 8, ParamEnd 9,
RequestProcess 10. Node events (`spa/include/spa/node/event.h:20-25`): Error 0,
Buffering 1, RequestRefresh 2, RequestProcess 3.

`spa/include/spa/node/node.h`: node change mask FLAGS 1, PROPS 2, PARAMS 4 (`:44-46`);
node flags RT 1, IN_DYNAMIC_PORTS 2, OUT_DYNAMIC_PORTS 4, IN_PORT_CONFIG 8,
OUT_PORT_CONFIG 16, NEED_CONFIGURE 32, ASYNC 64 (`:49-58`);
port change mask FLAGS 1, RATE 2, PROPS 4, PARAMS 8 (`:76-79`);
port flags REMOVABLE 1, OPTIONAL 2, CAN_ALLOC_BUFFERS 4, IN_PLACE 8, NO_REF 16,
LIVE 32, PHYSICAL 64, TERMINAL 128, DYNAMIC_DATA 256 (`:82-97`);
`SPA_NODE_BUFFERS_FLAG_ALLOC 1` (`:237`).
Direction: INPUT 0, OUTPUT 1 (`defs.h:83-84`). `SPA_ID_INVALID = 0xffffffff` (`defs.h:204`).

### 3.10 Memory flags (`src/pipewire/mem.h:25-44`)

memblock flags (the `flags` of `add_mem`): READABLE 1, WRITABLE 2 (server masks to these:
`src/pipewire/impl-client.c:382-384`); internal SEAL 4, MAP 8, DONT_CLOSE 16.

---

## 4. ClientNode protocol

`PW_TYPE_INTERFACE_ClientNode = "PipeWire:Interface:ClientNode"`,
**`PW_VERSION_CLIENT_NODE 5`** (`cn.h:23-25`). Factory name `"client-node"`
(`rn.c:1207-1212`). Create with `Core.create_object("client-node",
"PipeWire:Interface:ClientNode", 5, props, new_id)`. Version 0 would select the
legacy implementation (`src/modules/module-client-node.c:80-84`). The server gates
`port_set_mix_info` on version >= 4 (`cn.c:1457,1484`) and the transport writefd
semantics on version >= 5 (`cn.c:1136-1144`).

### 4.1 Opcodes (`cn.h:38-50,221-228`)

Methods (C->S): get_node 1, **update 2, port_update 3, set_active 4**, event 5,
port_buffers 6.

Events (S->C): **transport 0, set_param 1, set_io 2**, event 3, **command 4**,
add_port 5, remove_port 6, **port_set_param 7, port_use_buffers 8, port_set_io 9,
set_activation 10, port_set_mix_info 11**.

All method demarshalers require only X permission (`cn-pn.c:1179-1189`).

### 4.2 Field type legend

`I`=Int, `Id`=Id, `L`=Long, `B`=Bool, `S`=String, `Fd`=Fd index, `P`=any Pod
(Object or None), `St`=Struct.

### 4.3 Events (server marshal / libpipewire demarshal)

| event | payload `Struct{...}` | cite |
|---|---|---|
| transport | `Fd readfd, Fd writefd, I mem_id, I offset, I size` | `cn-pn.c:676-693`, `357-384` |
| set_param | `Id id, I flags, P param` | `cn-pn.c:695-710`, `386-402` |
| set_io | `Id id, I mem_id, I offset, I size` | `cn-pn.c:905-922`, `657-674` |
| event | `P event` | `cn-pn.c:712-723` |
| command | `P command` (Object type 0x30002, id = command) | `cn-pn.c:725-737`, `422-438` |
| add_port | `I direction, I port_id, St dict` | `cn-pn.c:739-758` |
| remove_port | `I direction, I port_id` | `cn-pn.c:760-774` |
| port_set_param | `I direction, I port_id, Id id, I flags, P param` | `cn-pn.c:776-797`, `480-499` |
| port_use_buffers | see 4.7 | `cn-pn.c:799-852`, `501-579` |
| port_set_io | `I direction, I port_id, I mix_id, Id id, I mem_id, I offset, I size` | `cn-pn.c:854-879`, `581-603` |
| set_activation | `I node_id, Fd signalfd, I mem_id, I offset, I size` | `cn-pn.c:881-903`, `605-630` |
| port_set_mix_info | `I direction, I port_id, I mix_id, I peer_id, St dict` | `cn-pn.c:924-948`, `632-655` |

Notes:

* `mem_id == 0xffffffff` in set_io / port_set_io / set_activation means "clear/remove"
  (`rn.c:410-413,766-769,828-831`; server side `cn.c:402-405,718-721,1289-1295`).
  In that case the fd index is also invalid (`0xffffffff`).
* `param` may be None (param removed/cleared), e.g. `port_set_param(Format, None)`
  when the port is reset (`src/pipewire/impl-port.c:353`).
* `add_port` / `remove_port`: libpipewire answers with an error (`rn.c:502-521`). The
  server only sends add_port if something calls `spa_node_add_port` on your node
  (e.g. link-factory when your port is already linked, 7.3). Do not set
  dynamic-port node flags.

### 4.4 update (method 2)

`cn-pn.c:163-222` (marshal), `967-1019` (server demarshal), server handler
`cn.c:960-978`.

```
Struct {
  I change_mask            // PW_CLIENT_NODE_UPDATE_PARAMS=1 | PW_CLIENT_NODE_UPDATE_INFO=2 (cn.h:253-254)
  I n_params
  P param[0] ... P param[n_params-1]     // inline, NOT in a nested struct; each Object (or None)
  St info  |  None                       // None when no info
}
info = Struct {
  I max_input_ports
  I max_output_ports
  L change_mask            // masked to FLAGS|PROPS|PARAMS (1|2|4)
  L flags                  // SPA_NODE_FLAG_*
  I n_items                // dict items inline (0 unless change_mask&PROPS)
  S key, S value, ...      // n_items pairs
  I n_info_params          // 0 unless change_mask&PARAMS
  Id param_id, I param_flags, ...        // n_info_params pairs
}
```

Server: `UPDATE_PARAMS` replaces the node-level param list; `UPDATE_INFO` emits node
info (max ports, flags, props merged into node properties) (`cn.c:969-975`,
`src/pipewire/impl-node.c:1522-1560`). Max 4096 params, 128 param infos, 1024 dict
items (`cn-pn.c:16-18`).

What libpipewire sends for a pw_stream input once at init (`rn.c:954-966,231-295`,
`src/pipewire/stream.c:1943-1970`): change_mask=3, all node params (EnumFormat
etc. also at node level), info {max_in=1, max_out=0, mask=7, flags=RT|ASYNC (0x41)
for non-RT streams, all node properties, params [PropInfo 0, Props W, EnumFormat (R if any),
Format W]}. Minimal and sufficient: change_mask=2 (INFO), 0 params, info
{1, 0, mask=1 (FLAGS), flags=0x41 or 0x1, 0 items, 0 info params}. Node properties are
already set from create_object.

### 4.5 port_update (method 3)

`cn-pn.c:224-286` (marshal), `1021-1078` (server demarshal), server handler
`cn.c:980-1026`, `do_update_port` `cn.c:497-528`.

```
Struct {
  I direction             // 0 = input
  I port_id               // 0
  I change_mask           // PW_CLIENT_NODE_PORT_UPDATE_PARAMS=1 | ..._INFO=2 (cn.h:274-275); 0 = REMOVE port
  I n_params
  P param[0..n_params-1]  // inline, each Object
  St info | None
}
info = Struct {
  L change_mask           // masked to FLAGS|RATE|PROPS|PARAMS (1|2|4|8)
  L flags                 // SPA_PORT_FLAG_*
  I rate_num, I rate_denom
  I n_items, (S key, S value)*        // always sent (not gated by PROPS)
  I n_params, (Id id, I flags)*       // always sent
}
```

Semantics:

* `change_mask == 0` removes the port (`cn.c:996-1004`).
* A new port_id is accepted if `port_id <= current map size` and free
  (`cn.c:37,1008-1015`). Use port 0.
* `PARAMS` **replaces the whole port param list** (`cn.c:505-508`,
  `update_params` `cn.c:155-190`). Always resend every param (EnumFormat entries,
  current Format, Buffers, Meta, IO) in each PARAMS update.
* `INFO` with info present creates the server port (first time) or updates it
  (`cn.c:510-526`, `impl-node.c:1579-1610`). The `params` id/flags list becomes the
  server port's param info (`src/pipewire/impl-port.c:518-560`).
* **Stability rule:** after linking, if the param-info flags for EnumFormat change
  (any bit, including SERIAL) and have READ set, the server emits param_changed and the
  link renegotiates from scratch (`impl-port.c:536-541,426`,
  `src/pipewire/impl-link.c:950-973`). Keep EnumFormat's info flags constant
  (always `READ`). Changing flags of Format/Buffers/Meta does not relink.
* Listing `Latency` or `Tag` with WRITE makes the server push those params to you
  (`impl-port.c:543-556,1615,1690`). Omit them to avoid extra port_set_param traffic.
* Server enumeration of your params (`EnumFormat`, `Format`, `Buffers`, `Meta`) is
  served purely from the list you sent, filtered by object id
  (`cn.c:585-640`); the param-info READ flag is not checked there. Returning nothing
  for an id yields `-ENOENT` (`cn.c:639`).

Recommended first port_update (mirrors pw_stream minus extras,
`stream.c:1972-1991`, `rn.c:297-367`):

```
direction=0, port_id=0, change_mask=3,
params = [ EnumFormat#1, EnumFormat#2, ..., (optional) ParamIO{id=Buffers,size=8} ],
info = { change_mask = FLAGS|RATE|PROPS|PARAMS (0xf), flags = 0, rate = 0/1,
         props = { "port.name": "input_0" }   (optional),
         params = [ (EnumFormat,READ), (Meta,0), (IO,READ), (Format,WRITE), (Buffers,0) ] }
```

Do **not** set `SPA_PORT_FLAG_CAN_ALLOC_BUFFERS` (otherwise you must allocate
memory and call `port_buffers`; `impl-link.c` do_allocation, `rn.c:722-727`).

After receiving `port_set_param(Format)`, libpipewire (via the app's
`param_changed` -> `pw_stream_update_params`) sends another port_update with all
params including the current Format and Format info flags READWRITE
(`stream.c:907-950`, `rn.c:1040-1058`). Send it **before** replying to the ping
that follows port_set_param, so the server sees your Format/Buffers/Meta before it
negotiates buffers. Reporting the current Format matters for later re-checks:
`do_negotiate` re-reads your Format when your port is already configured and the node is
idle, and fails the link if it gets nothing (`impl-link.c:404-423`).

### 4.6 set_active (method 4)

`Struct { B active }` (`cn-pn.c:288-299`; gcc payload
`10 00 00 00 0e 00 00 00 04 00 00 00 02 00 00 00 01 00 00 00 00 00 00 00`).
Server calls `pw_impl_node_set_active` (`cn.c:1028-1033`). Inactive nodes are never
made runnable or scheduled (`src/pipewire/context.c:784-789,900-916`). libpipewire
sends it on transport (`rn.c:225-226`) and on active changes (`rn.c:1096-1105`).

### 4.7 port_use_buffers (event 8)

Server marshal `cn-pn.c:799-852`, libpipewire demarshal `cn-pn.c:501-579`, server
construction `cn.c:748-893`, libpipewire handling `rn.c:589-738`.

```
Struct {
  I direction, I port_id, I mix_id, I flags,     // flags & SPA_NODE_BUFFERS_FLAG_ALLOC (1): you must allocate
  I n_buffers                                    // <= 64; 0 = clear buffers
  repeated n_buffers times:
    I mem_id, I offset, I size                   // region holding metas + chunks (+ MemPtr data)
    I n_metas                                    // <= 16
    repeated n_metas: Id meta_type, I meta_size
    I n_datas                                    // <= 64
    repeated n_datas: Id data_type, I data, I flags, I mapoffset, I maxsize
}
```

* Buffer ids are the array indexes 0..n_buffers-1 (`rn.c:636`). `spa_io_buffers.buffer_id`
  refers to these.
* `mix_id`: for an input port this is the link's mix id (same id as in
  `port_set_mix_info` and `port_set_io`); `SPA_ID_INVALID` for output ports
  (`cn.c:773-774`). libpipewire requires a known mix (`rn.c:603-607`).
* For input ports the server sends flags = 0 (`impl-link.c` do_allocation passes 0 for
  the input `pw_impl_port_use_buffers`).
* Data entry `data_type` on the wire (`cn.c:855-885`):
  * `SPA_DATA_MemId` (4): the real memory is `MemFd`/`DmaBuf`; `data` = mem id from a
    prior `Core.add_mem` whose `type` is the real type and whose fd is the memory.
  * `SPA_DATA_MemPtr` (1): memory lives inside this buffer's region; `data` = byte
    offset from the region start (`cn.c:876-879`, `rn.c:706-711`). Happens when the
    server allocated the data itself (producer without ALLOC_BUFFERS,
    `src/pipewire/buffers.c:80-84`).
  * `SPA_ID_INVALID` type: invalid memory (`cn.c:880-884`).
* `flags` per data are `SPA_DATA_FLAG_*`; `mapoffset`/`maxsize` describe the fd range.
* No reply other than the pong to the following ping. If `flags & ALLOC` you would have
  to answer with `port_buffers` (`cn-pn.c:314-355`); never happens for an input port
  without `CAN_ALLOC_BUFFERS`.

### 4.8 port_set_io (event 9)

`(direction, port_id, mix_id, Id io_id, mem_id, offset, size)`. For `io_id ==
SPA_IO_Buffers (1)` the region is the 8-byte `spa_io_buffers` shared between you
and the producer (4.11, 6). Sent when the link activates (`impl-link.c:672-690`,
`cn.c:1562-1584,680-733`). `mem_id == 0xffffffff` clears it (link deactivated).
Other io ids on ports may appear (`RateMatch`), ignore them.

### 4.9 set_io (event 2)

Node-level io areas. The server sets `SPA_IO_Position` (7, size 1688) and
`SPA_IO_Clock` (3, size 160) pointing into an activation record
(`impl-node.c:707-735`, and on driver change `impl-node.c:897-902` to the
driver's activation), marshaled as `mem_id` + `offset` within that block
(`cn.c:380-415`): offset 560 for Position, 560 for Clock (`position.clock` is at
offset 0 of position, see 6.2). Optional to map; useful for clock info.

### 4.10 set_activation (event 10)

`(node_id, Fd signalfd, mem_id, offset=0, size=2312)` (`cn.c:1249-1298`).
Adds a peer activation record and the eventfd used to wake that node
(`rn.c:812-889`). With `mem_id == 0xffffffff` (and no fd) it removes the first entry
with that `node_id` (`rn.c:870-882`). You receive this for:

* your own node id at registration, typically twice (`cn.c:1328` and
  `impl-node.c:724` via `update_io` from `impl-node.c:802-803`), and removals/additions
  of your own id when the driver changes (`cn.c:1660-1668`, `impl-node.c:910-911`);
* your driver node (`cn.c:1660-1668`): this is the one you must signal when done.

libpipewire appends every non-removed entry to the list of targets it triggers after
processing (`rn.c:801-810,862-863`), including your own id. Decrementing your own
pending after you have been woken only drives it from 0 to -1, which never signals; the
driver resets it at the next cycle (`impl-node.c:1823-1828`). Skipping your own
`node_id` (from bound_props / transport, 4.13) is therefore equivalent and simpler.

### 4.11 port_set_mix_info (event 11)

`(direction, port_id, mix_id, peer_id, dict)`. `peer_id != 0xffffffff`: a link
(mix) was created on your port; `peer_id` is the peer port's global id. `peer_id ==
0xffffffff`: mix removed; clear its buffers and io (`rn.c:909-936`,
`cn.c:1420-1499`). Sent before negotiation for that link.

### 4.12 transport (event 0)

`(Fd readfd, Fd writefd, mem_id, offset=0, size=2312)` (`cn.c:1300-1334`):

* `readfd` = the server-side node's eventfd (`node->source.fd`). Peers/driver write it
  to wake you. Poll it (`rn.c:220-221`; the server never polls it for remote nodes,
  `impl-node.c:177-178,1765`).
* `writefd` = server's `data_source` eventfd. With version >= 5 a write makes the server
  emit "complete" for your node (`cn.c:1117-1146`); libpipewire only writes it when the
  node is driving and the profiler flag is set (`rn.c:1176-1188`). A follower sink
  never writes it.
* `mem_id/offset/size`: your `pw_node_activation` (6.2). Map read-write.
  libpipewire takes the node id from `activation->position.clock.id`
  (`rn.c:211-214`; set by server at `impl-node.c:786`).

### 4.13 Server-side sequence in detail

1. `create_object`: server creates resource, `pw_impl_client_node_new`
   (`cn.c:1700-1797`), node is `remote=true` (`cn.c:1765`), created with
   `PW_SPA_NODE_FLAG_ASYNC` so registration waits for a sync (`cn.c:1747-1752`,
   `src/modules/spa/spa-node.c:111-112`): **Core.ping(id=client-node id)**.
2. Your `update`/`port_update` (sent right after create_object) are processed before
   your pong; the port is created then (`impl-node.c:1599-1610`).
3. On pong: `pw_impl_node_register` (`spa-node.c:48-59`) ->
   `pw_impl_node_initialized` -> `node_initialized` (`cn.c:1359-1378`) creates the
   data eventfd and the first io area (memfd of 4096 bytes = 512 `spa_io_buffers`
   slots, `cn.c:34,1336-1357`) -> `pw_impl_client_node_registered`
   (`cn.c:1300-1334`): `add_mem` for the activation block (from
   `pw_mempool_import_block`, emitted through `pool_added`,
   `impl-client.c:375-386`), `bound_props(your_id, node_global_id, props)`
   (`resource.c:192-212`), `transport`, `set_activation(self)`. Then `update_io` sends
   `set_io(Position)`, `set_io(Clock)`, another `set_activation(self)`
   (`impl-node.c:707-735,802-803`). Ports are registered after (`impl-node.c:805-808`).
4. Link creation: `port_set_mix_info` per new mix (`cn.c:1457-1460`); driver
   assignment sends add_mem + set_activation for the driver and removal for the old
   driver (initially yourself) (`impl-node.c:860-913`, `cn.c:1660-1668`).
5. Negotiation (`impl-link.c:323-492`, `context.c:644-779`): when both ports need a
   format, the server enumerates **your** EnumFormat (input) one by one, and filters the
   producer's EnumFormat list with each (`context.c:732-768`), fixates
   (`impl-link.c:364-365`), sets object id to Format, then `port_set_param(Format)` on
   output and input. You **receive** the Format; you never pick it.
   Each set is async: Core.ping -> pong.
6. Allocation (`impl-link.c:545-665`, `buffers.c:215-342`): Buffers and Meta params are
   intersected; since the producer is a driver (believed for Mutter) the producer's
   params take priority (`PW_BUFFERS_FLAG_IN_PRIORITY`, `impl-link.c:595-596`,
   `buffers.c:234-238`). Your missing Buffers/Meta params mean "accept the other side"
   (`buffers.c:155-186`). Because a remote node is involved, `SHARED_MEM` removes MemPtr
   from the allowed types and defaults to MemFd (`buffers.c:307-312`). Then
   `port_use_buffers` on the producer (with ALLOC if it can allocate), and after it
   completes, on your input with the same buffers (`impl-link.c` 618-655).
7. Activation (`impl-link.c:672-700`): `port_set_io(Buffers)` on input and output with
   the same memory (`impl-link.c:530-542`): the slot comes from **your** client-node's io
   area (`cn.c:1450-1452`) and is shared with the producer.
8. Node state RUNNING: `command(Start)` (`impl-node.c` start_node), async: ping -> pong.
   Only after it completes is your node added to the driver's schedule
   (`impl-node.c:364-376,160-176`).
9. Idle/suspend: `command(Pause)` / `command(Suspend)`; on suspend the server clears
   formats/buffers (`port_set_param(Format, None)`, `port_use_buffers(n=0)`).

---

## 5. Memory

### 5.1 add_mem / remove_mem

* `add_mem(Int id, Id type, Fd fd, Int flags)` (`pn.c:575-589`): `id` is a per-client
  mem id assigned by the server's client pool, `type` is a `spa_data_type`
  (MemFd 2 or DmaBuf 3), `flags` = READABLE 1 | WRITABLE 2 (`impl-client.c:382-384`).
  libpipewire imports it and expects the ids to be sequential, raising an error otherwise
  (`src/pipewire/core.c:76-90`); just key by `id`.
* `remove_mem(Int id)` (`pn.c:591-602`): drop the id; unmap any mapping of it and close
  the fd (`core.c:102-107`).
* Every mem id referenced by transport, set_activation, set_io, port_set_io,
  port_use_buffers (region and MemId data) was announced by add_mem earlier on the same
  socket (the import that emits add_mem happens before the referencing message is
  marshaled: e.g. `cn.c:1254,1309,393-394,709-710,829,867`).

### 5.2 Mapping a (mem_id, offset, size) region

`pw_mempool_map_id` -> `pw_memblock_map` (`src/pipewire/mem.c:357-420`,
`pw_map_range_init` `src/pipewire/mem.h:175-182`):

```
page   = sysconf(_SC_PAGESIZE)
aoff   = offset rounded down to page
start  = offset - aoff
msize  = round_up(start + size, page)
base   = mmap(NULL, msize, PROT_READ|PROT_WRITE, MAP_SHARED, fd, aoff)
ptr    = base + start
```

It first checks `offset + size <= fstat(fd).st_size` (`mem.c:374-387`). libpipewire maps
activation, io areas and buffer regions with READWRITE (`rn.c:204-205,414-415,612,
771-772,832-833`). Mappings of the same block are shared/refcounted; per region mapping
is fine.

### 5.3 Buffer region layout (metas and chunks)

The server allocates one memfd for all buffers of a link (`buffers.c:104-117`) and lays
each buffer out as (`spa/include/spa/buffer/alloc.h:196-236`):

```
region (mem_id, offset, size) from port_use_buffers:
  meta[0] data, size meta[0].size rounded up to 8
  meta[1] data ...
  ...
  chunk[0] (16 bytes), chunk[1], ... chunk[n_datas-1]
  (MemPtr data, if any, aligned, at the offset given in the data entry)
```

libpipewire computes exactly this (`rn.c:670-685`):

```
off = 0
for each meta j: meta_ptr[j] = region + off; off += round_up(meta_size[j], 8)
for each data j: chunk_ptr[j] = region + off + 16*j
```

Metas appear in the order of the negotiated Meta params. If `n_metas == 0`, the region
starts with the chunks (`cn.c:803-808`). The region (and thus chunks) are in the
server-allocated block, not in the producer's data fd; the producer writes chunks through
its own mapping of the same block.

### 5.4 Data pointers

* MemId -> MemFd/DmaBuf: libpipewire replaces with the block's fd/type (`rn.c:689-705`)
  and pw_stream maps it if `PW_STREAM_FLAG_MAP_BUFFERS` (`stream.c:983-997`) with
  (`stream.c:800-829`):
  `pw_map_range_init(mapoffset, maxsize, pagesize)`;
  `mmap(NULL, range.size, PROT_READ, MAP_SHARED, fd, range.offset)`;
  `data = base + range.start`. Input streams map with PROT_READ only (`stream.c:969`).
  You can map once per buffer at Format/use_buffers time and keep it.
* MemPtr: `data = region_ptr + data_field` (`rn.c:706-711`).
* Valid bytes: `data + (chunk.offset % maxsize)`, `min(chunk.size, maxsize)` bytes,
  row stride `chunk.stride` (`buffer.h:38-51`). Check `chunk.flags & CORRUPTED` and
  `chunk.size == 0` (no pixel update).

---

## 6. Data and activation path

### 6.1 `pw_node_activation_state` (12 bytes, `src/pipewire/private.h:514-525`)

| offset | type | field |
|---|---|---|
| 0 | i32 | status (result of process) |
| 4 | i32 | required |
| 8 | i32 | pending |

`pw_node_activation_state_dec(s)` is `__atomic_sub_fetch(&s->pending, 1, SEQ_CST) == 0`
(`private.h:525`, `spa/include/spa/utils/atomic.h:19`). Reset: `pending = required`
(`private.h:520-523`).

### 6.2 `struct pw_node_activation` (`private.h:551-605`), sizeof = 2312 (gcc)

| offset | size | field |
|---|---|---|
| 0 | 4 | `u32 status` : NOT_TRIGGERED 0, TRIGGERED 1, AWAKE 2, FINISHED 3 (`private.h:552-555`) |
| 4 | 4 | bitfield word: bit0 `version`, bit1 `pending_sync`, bit2 `pending_new_pos` (gcc verified on x86_64) |
| 8 | 12 | `state[0]` : status @8, required @12, **pending @16** |
| 20 | 12 | `state[1]` : status @20, required @24, pending @28 |
| 32 | 8 | `u64 signal_time` |
| 40 | 8 | `u64 awake_time` |
| 48 | 8 | `u64 finish_time` |
| 56 | 8 | `u64 prev_signal_time` |
| 64 | 184 | `spa_io_segment reposition` |
| 248 | 184 | `spa_io_segment segment` |
| 432 | 64 | `u32 segment_owner[16]` |
| 496 | 60 | `u32 padding[15]` |
| 556 | 4 | `u32 flags` (PROFILER = 1) |
| 560 | 1688 | `spa_io_position position` |
| 2248 | 8 | `u64 sync_timeout` |
| 2256 | 8 | `u64 sync_left` |
| 2264 | 12 | `float cpu_load[3]` |
| 2276 | 4 | `u32 xrun_count` |
| 2280 | 8 | `u64 xrun_time` |
| 2288 | 8 | `u64 xrun_delay` |
| 2296 | 8 | `u64 max_delay` |
| 2304 | 4 | `u32 command` (NONE 0, START 1, STOP 2) |
| 2308 | 4 | `u32 reposition_owner` |

`spa_io_position` (1688, `io.h:257-270`): `clock` @0 (160), `video` @160 (40),
`i64 offset` @200, `u32 state` @208, `u32 n_segments` @212, `segments[8]` @216.
`spa_io_clock` (160, `io.h:112-134`): flags @0, id @4, name[64] @8, `u64 nsec` @72,
`rate` (Fraction) @80, `u64 position` @88, `u64 duration` @96, `i64 delay` @104,
`f64 rate_diff` @112, `u64 next_nsec` @120, `target_rate` @128,
`u64 target_duration` @136, `u32 target_seq` @144, `u64 xrun` @152.
So in the activation: `position.clock.id` @564, `clock.nsec` @632, `clock.duration` @656.

The client touches only: `status`, the `pending_sync` bit, `state[0].status`,
`awake_time`, `finish_time` on its own record, and `state[0].pending`, `status`,
`signal_time` on target records.

### 6.3 What libpipewire does when the readfd fires

Client side runs the generic `pw_impl_node` code on the exported node
(`impl-node.c:1289-1310` node_on_fd_events -> `process_node` `impl-node.c:1210-1273`);
`node->rt.target.activation` is the transport activation (`rn.c:211`), target list =
set_activation entries (`rn.c:801-810`):

1. `read(readfd, &u64, 8)`; a value > 1 means missed wakeups (`impl-node.c:1300-1304`).
2. `nsec = CLOCK_MONOTONIC`; `a->status = AWAKE (2)`; `a->awake_time = nsec`
   (`impl-node.c:1219-1223`).
3. If `node.transport.sync` is not set: `a->pending_sync = false` (clear bit 1 of the
   word at offset 4, plain read-modify-write) (`impl-node.c:1225-1227,940`).
4. Input mixers run: for the input port, `schedule_mix_input` copies the shared io
   (`*port_local_io = *mix_io`) and sets `mix_io->status = NEED_DATA` (buffer_id left
   unchanged) (`src/pipewire/impl-port.c:219-237`). Then the node (pw_stream) runs
   `impl_node_process_input` on the local copy: if `status == HAVE_DATA` and buffer_id is
   valid, the buffer is queued for the app (`stream.c:1050-1058`). Returned status is
   `NEED_DATA|HAVE_DATA (3)` (`stream.c:1081`).
5. `a->state[0].status = status` (`impl-node.c:1249`).
6. `nsec = CLOCK_MONOTONIC`; `a->status = FINISHED (3)`; `a->finish_time = nsec`
   (`impl-node.c:1251-1255`).
7. If not driving: `trigger_targets` (`impl-node.c:1259-1260,1161-1182`): for each
   target `t`: `if (atomic_dec(&t->activation->state[0].pending) == 0) {
   t->activation->status = TRIGGERED (1); t->activation->signal_time = nsec;
   write(t->fd, u64 1, 8); }`. eventfd write is a native-endian u64
   (`spa/plugins/support/system.c:206-211`).

### 6.4 Go equivalent (sink, one input port, one mix)

```
on readfd readable:
  read 8 bytes
  now := monotonic ns
  A := own activation (from transport)
  store u32 A[0]   = 2                 // AWAKE
  store u64 A[40]  = now
  A[4] &^= 2                           // clear pending_sync
  if io != nil:                        // spa_io_buffers from port_set_io
     st := i32 io[0]; id := u32 io[4]
     if st == 2 && id < nBuffers { consume buffer id (data + metas) }
     store i32 io[0] = 1               // NEED_DATA, leave buffer_id
  store i32 A[8]   = 3                 // state[0].status = NEED_DATA|HAVE_DATA
  now2 := monotonic ns
  store u32 A[0]   = 3                 // FINISHED
  store u64 A[48]  = now2
  for each target T (set_activation entries, node_id != own id):
     if atomic.AddInt32(&T[16], -1) == 0 {
        store u32 T[0]  = 1            // TRIGGERED
        store u64 T[32] = now2
        write(T.fd, uint64(1) little-endian)
     }
```

Do this on **every** wakeup, also before you have an io area or buffers (the io pointer
is NULL then; libpipewire's stream returns -EIO but `process_node` still triggers
targets: `stream.c:1044-1045`, `impl-node.c:1249-1260`). Failing to decrement the driver
stalls the cycle for every node on that driver (the driver then logs "graph not
finished", `impl-node.c:1790-1797`).

### 6.5 Who wakes you and why the counts work

Server side, joining a driver increments your `state[0].required` once
(`impl-node.c:86-121`, driver triggers you), and activating a link from the producer
increments it once more (`src/pipewire/impl-link.c:93-106`, the producer triggers you as
a peer). At cycle start the driver resets every target's `pending = required`, sets
status NOT_TRIGGERED (`impl-node.c:1823-1828`) and decrements via `trigger_targets`; the
producer decrements again when it finishes. When your pending hits 0 your readfd is
written. Your own decrement of the driver's pending completes the cycle. Mutter's
client receives your activation via set_activation as both peer and follower and does
the decrementing on its side; you never manipulate `required`.

### 6.6 Buffer ownership

The producer (a pw_stream, output) works on a local copy of its io and its output "tee"
copies that into the shared io and resets its local status to NEED_DATA
(`impl-port.c:184-200`). In its next `process_output` it therefore recycles the buffer it
previously sent, independent of what you write (`stream.c:1101-1106`). Consequences:

* The buffer you read is valid until the producer's next cycle (next frame when the
  producer is the driver). Copy what you need, or finish reading, before then.
* Still write `status = NEED_DATA` after reading, otherwise a later cycle without a new
  frame would make you see the stale HAVE_DATA again (`impl-port.c:229-234` does the same).
* libpipewire's consumer-side "recycle" writes go to its local io copy only
  (`stream.c:1067-1077`), so nothing more is required on the shared io.

### 6.7 Command handling

Start: libpipewire sets the local io status to NEED_DATA and moves the stream to
STREAMING (`stream.c:713-728`, `rn.c:476-481`). Pause/Suspend: stop consuming
(`rn.c:469-488`). Unknown commands: libpipewire sends Core.error -ENOTSUP
(`rn.c:492-497`). In every case answer the following ping.

---

## 7. Making the server link and start the stream

### 7.1 Node properties (create_object dict)

What pw_stream puts on a video input node (`stream.c:1520-1548,2010-2035`):

| key | value | why |
|---|---|---|
| `media.type` | `Video` | used for media.class (`stream.c:2030-2035`) |
| `media.category` | `Capture` | conventional for screen cast consumers (not required by server) |
| `media.role` | `Screen` | same |
| `media.class` | `Stream/Input/Video` | session manager classification |
| `node.name` | your name | `stream.c:1537-1545` |
| `media.name` | your name | `stream.c:1524-1526` |
| `stream.is-live` | `true` | `stream.c:1535-1536` |
| `node.want-driver` | `true` | lets the graph assign a driver (`context.c:1300-1310`, `impl-node.c:1009-1013`); pw_stream default `stream.c:1547-1548` |
| `node.autoconnect` | `true` | only if you want WirePlumber to link (`stream.c:2014-2016`) |
| `node.target` | `<mutter node id>` | deprecated, but pw_stream still sets it from the connect target id and the comment says the portal relies on it (`stream.c:2010-2013`, `src/pipewire/keys.h:340`) |
| `target.object` | serial or name | only accepts `object.serial` or node name, not the global id (`keys.h:334-335`) |
| `node.dont-reconnect` | `true` | optional, pw_stream sets it for DONT_RECONNECT flag (`stream.c:2020-2022`) |

Do not set `node.driver=true` (`impl-node.c:942-956`). `node.always-process` is not
needed. Avoid `node.transport.sync`.

### 7.2 Requirements checklist

* Answer every `Core.ping` with `Core.pong(id, seq)` (section 0, item 1).
* Send `set_active(true)` (`cn.c:1028-1033`); inactive nodes never run.
* Port must exist (port_update with INFO) and have EnumFormat params
  (`context.c:737-751`). If your port returns `-ENOENT` for EnumFormat the server just
  takes the producer's format unfiltered (`context.c:741-744`), which may be DMA-BUF.
* EnumFormat without `VIDEO_modifier` so Mutter's SHM entry is chosen (2.7, 8).
* Do not set CAN_ALLOC_BUFFERS; do not list Latency/Tag; keep EnumFormat info flags stable.
* Handle `port_set_param(Format)`, `port_use_buffers`, `port_set_io`, `command(Start)`.
  The node is only scheduled after Start completes (`impl-node.c:364-376`).
* Link permission: the client needs R and L on both nodes (`impl-link.c:1207-1245`).
  A new client starts with permissions 0 for `PW_ID_ANY` (`src/pipewire/impl-client.c:466-467`);
  `module-access` grants full permissions to unrestricted (non-sandboxed) clients
  (`src/modules/module-access.c`, not traced in detail here).

### 7.3 Linking without the session manager: link-factory

`module-link-factory` is loaded by the default config
(`src/daemon/pipewire.conf.in:168`). Create a link with
`Core.create_object("link-factory", "PipeWire:Interface:Link", 3, props, new_id)`
(`src/modules/module-link-factory.c:360-430`; `PW_TYPE_INTERFACE_Link` and
`PW_VERSION_LINK 3` at `src/pipewire/link.h:32,36`) with:

| key | value |
|---|---|
| `link.output.node` | Mutter node global id (from D-Bus) |
| `link.output.port` | Mutter output port global id (recommended) |
| `link.input.node` | your node global id (from bound_props) |
| `link.input.port` | `0` (your local port id) or your port's global id |
| `object.linger` | `false` (link dies with your client) |

Port lookup (`module-link-factory.c:263-300`): the string is parsed as a number and tried
as a Port global id first, then as a local port id on the given node, then by
`port.name`/`port.alias`/`object.path`. Without `link.output.port` the factory takes the
node's first output port, but **if that port is already linked it tries to create a new
port** (`module-link-factory.c:180-206`), which a pw_stream producer rejects
(`rn.c:502-511`). So pass Mutter's port global id, found via the registry
(`global` events of type `PipeWire:Interface:Port` with props `node.id` = Mutter node id
and `port.direction` = `out`). Create the link after your node is registered (after
`bound_props`/`transport`). Set `node.autoconnect=false` in this mode so WirePlumber does
not also link the node.

---

## 8. Uncertainties

1. **Mutter specifics are not in this tree.** Believed (from memory of Mutter's
   `meta-screen-cast-stream-src.c`, unverified here): Mutter connects its stream with
   `PW_STREAM_FLAG_DRIVER | PW_STREAM_FLAG_ALLOC_BUFFERS`; offers one EnumFormat per
   modifier set with `VIDEO_modifier` flagged MANDATORY|DONT_FIXATE plus one without
   modifier for SHM; uses BGRx (and maybe BGRA) for SHM; fixed `VIDEO_size`,
   `framerate 0/1` and a `maxFramerate` range; publishes Buffers with
   `dataType = 1<<MemFd` for SHM and Meta params Header, VideoCrop, VideoDamage, Cursor;
   for cursor-only updates it may queue buffers with `chunk.size == 0` and/or
   `SPA_CHUNK_FLAG_CORRUPTED`. Verify with `pw-dump <mutter node id>` (EnumFormat on
   the port) and `PIPEWIRE_DEBUG=4` on your test machine.
2. **WirePlumber policy** (Ubuntu 24.04 ships WirePlumber 0.4.x) is not in this tree. I
   believe it honors `node.autoconnect=true` + `node.target=<id>` for stream-to-stream
   links (that is how pw_stream consumers like gnome-remote-desktop work), but the exact
   matching rules are unverified. The link-factory path (7.3) avoids the dependency.
3. Link-factory `create_object`: the type string must match the factory type exactly
   (`impl-core.c:312-313`); a too-high version is only logged (`impl-core.c:315-318`).
   Whether the default `module-access` setup on Ubuntu grants your (non-flatpak) client
   the R/L permissions on Mutter's node was not traced; it does for normal desktop
   clients in practice (pw-link works).
4. Exact interleaving of post-link events (mix_info, driver set_activation, set_io,
   port_set_param, use_buffers, port_set_io, Start) depends on the link state machine
   and work queue; the order in section 0 is the typical one, not a guarantee.
5. Whether you receive `set_activation(self)` exactly twice at registration follows from
   `cn.c:1328` plus `impl-node.c:724` as read; treat counts generically
   (append/remove-first semantics as in `rn.c`).
6. The `pending_sync` bit position (bit 1 of the u32 at offset 4) was verified with gcc on
   x86_64 little-endian; bitfield layout is ABI-dependent in principle.
