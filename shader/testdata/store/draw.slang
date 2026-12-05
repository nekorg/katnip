#language slang 2026
// store integration test: paints what persist holds as test colors.
//   top half     a column per bulk texel stride: green right, red wrong,
//                gray not ready
//   bottom half  0..199 marker, 200..399 slots (yellow: 8 bit exact only),
//                400..599 image against the bar
import kitty_custom_shader_types;
import strip;
import store;

static const float4 GREEN = float4(0.0, 1.0, 0.0, 1.0);
static const float4 RED = float4(1.0, 0.0, 0.0, 1.0);
static const float4 GRAY = float4(0.5, 0.5, 0.5, 1.0);
static const float4 YELLOW = float4(1.0, 1.0, 0.0, 1.0);

uint
expect(uint off, uint seed) {
    return (off * 31u + (off >> 8u) * 7u + seed * 101u) & 255u;
}

// the seed each page was written with rides after the page in the strip
uint
seed_of(Store st, KittyTextures t, KittyCustomShaderData d, uint page) {
    uint3 px = strip_data_px(st.s, t, d, st.page_texels + page / 3u);
    uint k = page % 3u;
    return k == 0u ? px.x : (k == 1u ? px.y : px.z);
}

float4
bulk(Store st, KittyTextures t, KittyCustomShaderData d, uint col) {
    bool missing = false;
    for (uint k = col; k < st.pages * st.page_texels; k += st.s.width) {
        uint page = k / st.page_texels;
        if (!store_page_ready(st, t, d, page)) {
            missing = true;
            continue;
        }
        uint seed = seed_of(st, t, d, page);
        for (uint j = 0u; j < 3u; j++) {
            if (store_u8(st, t, d, 3u * k + j) != expect(3u * k + j, seed))
                return RED;
        }
    }
    return missing ? GRAY : GREEN;
}

float4
slots(Store st, KittyTextures t, KittyCustomShaderData d, uint col) {
    bool exact = true;
    for (uint i = col; i < st.slot_texels; i += 200u) {
        float3 v = store_slot(st, t, d, i);
        float off = abs(v.x * 65535.0 - float((i * 7u) & 0xffffu));
        if (off > 65535.0 / 255.0 || any(abs(v.yz - float2(0.25, 0.75)) > 1.0 / 255.0))
            return RED;
        exact = exact && off < 0.5;
    }
    return exact ? GREEN : YELLOW;
}

float4
image(Store st, KittyTextures t, KittyCustomShaderData d) {
    for (uint i = 0u; i < 64u; i++) {
        StoreTexel x;
        x.kind = STORE_IMAGE;
        x.c = uint2((i * 29u) % st.s.width, i % st.image_rows);
        x.index = x.c.y;
        float4 want = store_bar(st, x, t, d);
        // between the two rows the texel covers is its centre
        float4 got = store_image(st, t, d, float2(float(x.c.x) + 0.5, float(2u * x.c.y + 1u)));
        if (any(abs(got - want) > 0.02))
            return RED;
    }
    return GREEN;
}

public float4
fragment_main(float4 color, KittyTextures t, KittyCustomShaderData d) {
    Store st = store_open(t, d);
    if (!st.ok)
        return color;
    float2 vp = float2(d.viewport_size_pixels);
    float2 p = floor(float2(t.pos.x * vp.x, (1.0 - t.pos.y) * vp.y)) - st.s.origin;
    if (p.x < 0.0 || p.y < 0.0 || p.x >= float(st.s.width) || p.y >= float(st.height))
        return color;
    uint2 c = uint2(p);
    uint mid = st.height / 2u;
    if (c.y >= 2u && c.y < mid)
        return bulk(st, t, d, c.x);
    if (c.y > mid && c.y + 1u < st.height && c.x < 600u) {
        if (!st.valid)
            return GRAY;
        if (c.x < 200u)
            return GREEN;
        if (c.x < 400u)
            return slots(st, t, d, c.x - 200u);
        return image(st, t, d);
    }
    return strip_hide(st.s, color, t, d);
}
