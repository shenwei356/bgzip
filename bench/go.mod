module github.com/shenwei356/bgzip/bench

go 1.25

require (
	github.com/biogo/hts v1.4.5
	github.com/shenwei356/bgzip v0.0.0
)

require github.com/klauspost/compress v1.20.5 // indirect

replace github.com/shenwei356/bgzip => ..
