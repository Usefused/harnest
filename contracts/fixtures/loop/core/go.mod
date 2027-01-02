module contract_loop

go 1.22

require github.com/usefused/harnest/sdk/go v0.0.0

// Harnest writes the matching unit SDK into .harnest/sdk/go when compiling this fixture.
replace github.com/usefused/harnest/sdk/go => ./.harnest/sdk/go
