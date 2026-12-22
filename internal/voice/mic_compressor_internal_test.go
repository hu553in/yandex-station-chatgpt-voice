package voice

import "testing"

func TestCompressorForModel(t *testing.T) {
	for _, model := range []string{"", "unrecognized", "Yandex Cucumber DVT20", "Yandex Cucumber DVT2\x00"} {
		pcm := []int16{100, -100}
		compressorForModel(model).process(pcm)
		want := int16(100)
		if model == "Yandex Cucumber DVT2\x00" {
			want = 3200
		}
		if pcm[0] != want || pcm[1] != -want {
			t.Fatalf("model %q produced %v", model, pcm)
		}
	}
}

func TestMicLevels(t *testing.T) {
	for _, v := range []int16{0, 15, 133, 192, 255, 1000, 5000, 16000, 32767, -32768} {
		var c micCompressor
		var pcm [320]int16
		for i := range pcm {
			pcm[i] = v
		}
		c.process(pcm[:])
		for _, out := range pcm {
			if out > 22300 || out < -22300 || int(out)*int(v) < 0 {
				t.Fatal(v, out)
			}
			if v >= -192 && v <= 192 && out != v*32 {
				t.Fatal(v, out)
			}
		}
	}
}

func TestMicTransition(t *testing.T) {
	for pos := range 320 {
		var c micCompressor
		var p [320]int16
		for i := range p {
			p[i] = 133
		}
		c.process(p[:])
		for i := range p {
			p[i] = 133
		}
		p[pos] = -32768
		c.process(p[:])
		if p[pos] > -22000 || p[pos] < -22300 {
			t.Fatal(pos, p[pos])
		}
		last := 0
		for j := range 30 {
			for i := range p {
				p[i] = 133
			}
			c.process(p[:])
			for _, s := range p {
				if int(s) < last || int(s) > 4256 {
					t.Fatal(j, s)
				}
				last = int(s)
			}
		}
		if last != 4256 {
			t.Fatal(last)
		}
	}
}

func TestMicRatio(t *testing.T) {
	for _, v := range []int16{192, 384, 768, 1536} {
		var c micCompressor
		p := []int16{v}
		q := []int16{16 * v}
		c.process(p)
		c.process(q)
		if delta := int(q[0]) - 2*int(p[0]); delta < -1 || delta > 1 {
			t.Fatal(v, p, q)
		}
	}
}
