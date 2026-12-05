#language slang 2026
// decoder for the katnip strip, see strip.go for the layout. import it from an
// effect shader:
//
//     import strip;
//     Strip s = strip_open(t, d);
//     if (!s.ok) return color;

import kitty_custom_shader_types;

static const uint3 MAGIC_A = uint3(75u, 78u, 80u);
static const uint3 MAGIC_B = uint3(31u, 213u, 106u);
static const uint VERSION = 1u;
static const uint HEADER_PX = 5u;
static const uint MAX_FIELD_PX = 32u;
static const uint CRC_NIBBLE[16] = { 0x0000u, 0x1021u, 0x2042u, 0x3063u, 0x4084u, 0x50a5u, 0x60c6u, 0x70e7u,
                                     0x8108u, 0x9129u, 0xa14au, 0xb16bu, 0xc18cu, 0xd1adu, 0xe1ceu, 0xf1efu };

public struct Strip {
    public bool ok;
    // top left pixel of the strip, from the top left of the viewport
    public float2 origin;
    public uint width;
    public uint field_px;
};

float
srgb(float x) {
    return x <= 0.0031308 ? 12.92 * x : 1.055 * pow(x, 1.0 / 2.4) - 0.055;
}

// the backbuffer is linear and premultiplied, images went in as 8 bit srgb,
// so this gets the exact bytes back
uint3
fetch(KittyTextures t, float2 vp, float2 p) {
    float4 c = t.backbuffer.Sample(float2((p.x + 0.5) / vp.x, 1.0 - (p.y + 0.5) / vp.y));
    float3 rgb = c.rgb / max(c.a, 1e-6);
    return uint3(uint(round(srgb(saturate(rgb.r)) * 255.0)), uint(round(srgb(saturate(rgb.g)) * 255.0)),
                 uint(round(srgb(saturate(rgb.b)) * 255.0)));
}

uint
crc_byte(uint crc, uint b) {
    crc = ((crc << 4u) ^ CRC_NIBBLE[(crc >> 12u) ^ (b >> 4u)]) & 0xffffu;
    return ((crc << 4u) ^ CRC_NIBBLE[(crc >> 12u) ^ (b & 0xfu)]) & 0xffffu;
}

uint
crc_px(uint crc, uint3 p) {
    return crc_byte(crc_byte(crc_byte(crc, p.x), p.y), p.z);
}

public Strip
strip_open(KittyTextures t, KittyCustomShaderData d) {
    Strip s;
    s.ok = false;
    s.width = 0u;
    s.field_px = 0u;
    float2 vp = float2(d.viewport_size_pixels);
    // padding includes kitty's cell grid centring, so this is exactly where
    // the program's top left pixel lands
    float left = d.active_window_padding.x * vp.x;
    float right = d.active_window_padding.z * vp.x;
    s.origin = round(float2(left, d.active_window_padding.w * vp.y));
    if (any(fetch(t, vp, s.origin) != MAGIC_A) || any(fetch(t, vp, s.origin + float2(1.0, 0.0)) != MAGIC_B))
        return s;
    uint3 p2 = fetch(t, vp, s.origin + float2(2.0, 0.0));
    uint3 p3 = fetch(t, vp, s.origin + float2(3.0, 0.0));
    uint3 p4 = fetch(t, vp, s.origin + float2(4.0, 0.0));
    s.width = p2.y * 256u + p2.z;
    s.field_px = p3.x;
    // a strip from before a resize is a stale strip
    if (p2.x != VERSION || float(s.width) != round(vp.x - left - right) || s.field_px > MAX_FIELD_PX)
        return s;
    uint crc = crc_px(crc_px(0xffffu, p2), p3);
    for (uint i = 0u; i < s.field_px; i++)
        crc = crc_px(crc, fetch(t, vp, s.origin + float2(float(HEADER_PX + i), 0.0)));
    s.ok = crc == p4.x * 256u + p4.y;
    return s;
}

// byte i of the fields
public uint
strip_u8(Strip s, KittyTextures t, KittyCustomShaderData d, uint i) {
    uint3 p = fetch(t, float2(d.viewport_size_pixels), s.origin + float2(float(HEADER_PX + i / 3u), 0.0));
    uint k = i % 3u;
    return k == 0u ? p.x : (k == 1u ? p.y : p.z);
}

// big endian u16 at byte i of the fields
public uint
strip_u16(Strip s, KittyTextures t, KittyCustomShaderData d, uint i) {
    return strip_u8(s, t, d, i) * 256u + strip_u8(s, t, d, i + 1u);
}

// pixel i of the data that follows the fields
public uint3
strip_data_px(Strip s, KittyTextures t, KittyCustomShaderData d, uint i) {
    return fetch(t, float2(d.viewport_size_pixels), s.origin + float2(float(HEADER_PX + s.field_px + i), 0.0));
}

// paints the strip over with the row under it
public float4
strip_hide(Strip s, float4 color, KittyTextures t, KittyCustomShaderData d) {
    float2 vp = float2(d.viewport_size_pixels);
    float2 p = floor(float2(t.pos.x * vp.x, (1.0 - t.pos.y) * vp.y));
    if (p.y != s.origin.y || p.x < s.origin.x || p.x >= s.origin.x + float(s.width))
        return color;
    float4 b = t.backbuffer.Sample(t.pos - float2(0.0, 1.0 / vp.y));
    return float4(b.rgb / max(b.a, 1e-6), b.a);
}
