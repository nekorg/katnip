#language slang 2026
// persist store, the shader side of Store. the layout is in store.go.
//
// the update pass, a group writing texture a, then a group running
// katnip_store_copy.slang into persist:
//
//     Store st = store_open(t, d);
//     StoreTexel x = store_texel(st, t, d);
//     if (x.kind == STORE_SLOT) return my_slot(...);
//     if (x.kind == STORE_IMAGE) return store_history(st, x, t, d, 0.8);
//     return store_update(st, x, t, d);
//
// any later group reads with store_ready, store_u8 and friends, store_slot
// and store_image.

import kitty_custom_shader_types;
import strip;

public static const uint STORE_OUTSIDE = 0u; // padding around the content area
public static const uint STORE_IMAGE = 1u;   // index is the image row
public static const uint STORE_MARKER = 2u;
public static const uint STORE_TABLE = 3u;   // index is the page
public static const uint STORE_SLOT = 4u;    // index is the slot
public static const uint STORE_BULK = 5u;    // index is the bulk texel
public static const uint STORE_SPARE = 6u;   // data texels past the last page

static const uint FIXED = 10u;
static const uint3 MARK = uint3(75u, 83u, 0u);

public struct Store {
    public Strip s;
    // where the store's fields start in the strip's
    public uint base;
    // the strip is there and its layout fits the panel
    public bool ok;
    // persist holds this generation's data
    public bool valid;
    public uint gen;
    public uint height;
    public uint page_texels;
    public uint slot_texels;
    public uint pages;
    // the page in this frame, 255 for none
    public uint page;
    public uint page_ver;
    public uint image_rows;
    public uint data_rows;
};

public struct StoreTexel {
    public uint kind;
    public uint index;
    // content pixel, from the top left
    public uint2 c;
};

// c is in content pixels, pixel centres at .5
float2
content_uv(Store st, KittyCustomShaderData d, float2 c) {
    float2 vp = float2(d.viewport_size_pixels);
    float2 p = st.s.origin + c;
    return float2(p.x / vp.x, 1.0 - p.y / vp.y);
}

public uint
store_bulk_at(Store st) {
    return 1u + st.pages + st.slot_texels;
}

// data texel k, as stored: rgb is the value, a is 1
public float4
store_raw(Store st, KittyTextures t, KittyCustomShaderData d, uint k) {
    uint2 c = uint2(k % st.s.width, st.height - 1u - k / st.s.width);
    return t.persist.Sample(content_uv(st, d, float2(c) + 0.5));
}

public uint3
store_bytes(float4 v) {
    return uint3(round(saturate(v.rgb) * 255.0));
}

public Store
store_open(KittyTextures t, KittyCustomShaderData d) {
    return store_open_at(t, d, 0u);
}

// for a program that keeps fields of its own before the store's
public Store
store_open_at(KittyTextures t, KittyCustomShaderData d, uint base) {
    Store st;
    st.s = strip_open(t, d);
    st.base = base;
    st.ok = false;
    st.valid = false;
    st.gen = 0u;
    st.height = 0u;
    st.page_texels = 1u;
    st.slot_texels = 0u;
    st.pages = 0u;
    st.page = 255u;
    st.page_ver = 0u;
    st.image_rows = 0u;
    st.data_rows = 0u;
    if (!st.s.ok || st.s.field_px * 3u < base + FIXED)
        return st;
    st.gen = strip_u8(st.s, t, d, base);
    st.height = strip_u16(st.s, t, d, base + 1u);
    st.page_texels = max(1u, strip_u16(st.s, t, d, base + 3u));
    st.slot_texels = strip_u16(st.s, t, d, base + 5u);
    st.pages = strip_u8(st.s, t, d, base + 7u);
    st.page = strip_u8(st.s, t, d, base + 8u);
    st.page_ver = strip_u8(st.s, t, d, base + 9u);
    st.image_rows = (st.height + 1u) / 2u;
    st.data_rows = st.height / 2u;
    float2 vp = float2(d.viewport_size_pixels);
    if (st.s.origin.y + float(st.height) > vp.y + 0.5 || base + FIXED + st.pages > st.s.field_px * 3u)
        return st;
    if (store_bulk_at(st) + st.pages * st.page_texels > st.data_rows * st.s.width)
        return st;
    st.ok = true;
    st.valid = all(store_bytes(store_raw(st, t, d, 0u)) == uint3(MARK.xy, st.gen));
    return st;
}

// what the fragment of the update pass at t.pos stands for
public StoreTexel
store_texel(Store st, KittyTextures t, KittyCustomShaderData d) {
    StoreTexel x;
    x.kind = STORE_OUTSIDE;
    x.index = 0u;
    x.c = uint2(0u);
    float2 vp = float2(d.viewport_size_pixels);
    float2 p = floor(float2(t.pos.x * vp.x, (1.0 - t.pos.y) * vp.y)) - st.s.origin;
    if (!st.ok || p.x < 0.0 || p.y < 0.0 || p.x >= float(st.s.width) || p.y >= float(st.height))
        return x;
    x.c = uint2(p);
    if (x.c.y < st.image_rows) {
        x.kind = STORE_IMAGE;
        x.index = x.c.y;
        return x;
    }
    uint k = (st.height - 1u - x.c.y) * st.s.width + x.c.x;
    uint bulk = store_bulk_at(st);
    if (k == 0u) {
        x.kind = STORE_MARKER;
    } else if (k <= st.pages) {
        x.kind = STORE_TABLE;
        x.index = k - 1u;
    } else if (k < bulk) {
        x.kind = STORE_SLOT;
        x.index = k - 1u - st.pages;
    } else if (k < bulk + st.pages * st.page_texels) {
        x.kind = STORE_BULK;
        x.index = k - bulk;
    } else {
        x.kind = STORE_SPARE;
    }
    return x;
}

// kitty premultiplies what a shader returns, so a premultiplied value goes
// back divided. at a = 1, which data texels always are, it stays exact
public float4
store_keep(float4 v) {
    return float4(v.rgb / max(v.a, 1e-6), v.a);
}

// what this fragment's texel held, nothing when persist is from another
// generation or was wiped. premultiplied
public float4
store_old(Store st, KittyTextures t) {
    return st.valid ? t.persist.Sample(t.pos) : float4(0.0, 0.0, 0.0, 1.0);
}

// the update pass for the store's own texels. image and slot texels keep
// what they had, they are the caller's to write
public float4
store_update(Store st, StoreTexel x, KittyTextures t, KittyCustomShaderData d) {
    // no strip means no layout to go by, leave persist as it is
    if (!st.ok || x.kind == STORE_OUTSIDE)
        return store_keep(t.persist.Sample(t.pos));
    if (x.kind == STORE_MARKER)
        return float4(float3(MARK.xy, st.gen) / 255.0, 1.0);
    float4 old = store_old(st, t);
    if (x.kind == STORE_TABLE && x.index == st.page)
        return float4(float(st.page_ver) / 255.0, 1.0, 0.0, 1.0);
    if (x.kind == STORE_BULK && x.index / st.page_texels == st.page)
        return float4(float3(strip_data_px(st.s, t, d, x.index - st.page * st.page_texels)) / 255.0, 1.0);
    return store_keep(old);
}

// page i holds the bytes of the version the strip lists
public bool
store_page_ready(Store st, KittyTextures t, KittyCustomShaderData d, uint i) {
    if (!st.valid || i >= st.pages)
        return false;
    uint3 e = store_bytes(store_raw(st, t, d, 1u + i));
    return e.y == 255u && e.x == strip_u8(st.s, t, d, st.base + FIXED + i);
}

// every page under bulk bytes [off, off+len) is ready
public bool
store_ready(Store st, KittyTextures t, KittyCustomShaderData d, uint off, uint len) {
    if (len == 0u)
        return st.valid;
    uint pb = st.page_texels * 3u;
    uint last = (off + len - 1u) / pb;
    if (last >= st.pages)
        return false;
    for (uint i = off / pb; i <= last; i++) {
        if (!store_page_ready(st, t, d, i))
            return false;
    }
    return true;
}

// bulk byte off. check store_ready first, unready pages hold anything
public uint
store_u8(Store st, KittyTextures t, KittyCustomShaderData d, uint off) {
    uint3 b = store_bytes(store_raw(st, t, d, store_bulk_at(st) + off / 3u));
    uint k = off % 3u;
    return k == 0u ? b.x : (k == 1u ? b.y : b.z);
}

// big endian, as PutU16 writes
public uint
store_u16(Store st, KittyTextures t, KittyCustomShaderData d, uint off) {
    return store_u8(st, t, d, off) * 256u + store_u8(st, t, d, off + 1u);
}

public uint
store_u32(Store st, KittyTextures t, KittyCustomShaderData d, uint off) {
    return store_u16(st, t, d, off) * 65536u + store_u16(st, t, d, off + 2u);
}

// slot i: three 16 bit unorm values, 8 bit on drivers without 16 bit
// textures. write a slot from the update pass as float4(v, 1)
public float3
store_slot(Store st, KittyTextures t, KittyCustomShaderData d, uint i) {
    return st.valid ? store_raw(st, t, d, 1u + st.pages + i).rgb : float3(0.0);
}

// the image at content pixel c (centres at .5), premultiplied. one texel
// covers two rows, so this is filtered vertically
public float4
store_image(Store st, KittyTextures t, KittyCustomShaderData d, float2 c) {
    float x = clamp(c.x, 0.5, float(st.s.width) - 0.5);
    float y = clamp(c.y * 0.5, 0.5, float(st.image_rows) - 0.5);
    return t.persist.Sample(content_uv(st, d, float2(x, y)));
}

// the bar under image texel x, its two rows averaged, premultiplied. the
// strip's row stands in for the row under it
public float4
store_bar(Store st, StoreTexel x, KittyTextures t, KittyCustomShaderData d) {
    float r0 = max(1.0, float(2u * x.c.y));
    float r1 = min(float(2u * x.c.y + 1u), float(st.height) - 1.0);
    float cx = float(x.c.x) + 0.5;
    float4 a = t.backbuffer.Sample(content_uv(st, d, float2(cx, r0 + 0.5)));
    float4 b = t.backbuffer.Sample(content_uv(st, d, float2(cx, r1 + 0.5)));
    return (a + b) * 0.5;
}

// the default image: the bar, with keep of the old image left each frame
public float4
store_history(Store st, StoreTexel x, KittyTextures t, KittyCustomShaderData d, float keep) {
    float4 now = store_bar(st, x, t, d);
    return store_keep(st.valid ? lerp(now, t.persist.Sample(t.pos), keep) : now);
}
