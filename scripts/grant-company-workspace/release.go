package main

// The signed v3.72.0 publication ties both digests to the first release with
// the company grant command. The operation must see this pair in production.
var reviewedRelease = release{
	revision: "3.72.0@sha256:d480df6eac4081b66de60dec7b4a4d85f787598a60e62759dc5701c45b3ac682",
	image:    "ghcr.io/devantler-tech/business-site@sha256:d0754549807902a5c2af391d8c076ef4aaa489d47bff9eceda2528cc9b41947d",
}
