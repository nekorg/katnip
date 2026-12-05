#language slang 2026
// copies the store's update pass from texture a into persist. a holds
// premultiplied values and kitty premultiplies again, so divide first
import kitty_custom_shader_types;

public float4
fragment_main(float4 color, KittyTextures t, KittyCustomShaderData d) {
    float4 v = t.a.Sample(t.pos);
    return float4(v.rgb / max(v.a, 1e-6), v.a);
}
