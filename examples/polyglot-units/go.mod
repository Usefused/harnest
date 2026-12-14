module polyglotunits

go 1.22

require github.com/usefused/harnest/sdk/go v0.0.0

// Harnest writes its bundled unit library here; run `harnest units sync` to create it.
replace github.com/usefused/harnest/sdk/go => ./.harnest/sdk/go
