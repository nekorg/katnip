#language slang 2026
// store integration test, the update pass
import kitty_custom_shader_types;
import strip;
import store;

public float4
fragment_main(float4 color, KittyTextures t, KittyCustomShaderData d) {
    Store st = store_open(t, d);
    // the test's stand in for kitty wiping persist: after the page come the
    // page seeds, then this flag
    if (st.ok) {
        uint3 px = strip_data_px(st.s, t, d, st.page_texels + st.pages / 3u);
        uint k = st.pages % 3u;
        if ((k == 0u ? px.x : (k == 1u ? px.y : px.z)) != 0u)
            return float4(0.0, 0.0, 0.0, 1.0);
    }
    StoreTexel x = store_texel(st, t, d);
    if (x.kind == STORE_SLOT)
        return float4(float((x.index * 7u) & 0xffffu) / 65535.0, 0.25, 0.75, 1.0);
    if (x.kind == STORE_IMAGE)
        return store_history(st, x, t, d, 0.5);
    return store_update(st, x, t, d);
}
