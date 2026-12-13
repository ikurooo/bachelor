```shell
cd rwasm
spin build
spin registry push ttl.sh/hello-spin:24h
cd ../
docker build -t rust-native:latest ./rust-native
docker save rust-native:latest | sudo k3s ctr images import -
sudo k3s ctr images pull ttl.sh/hello-spin:24h
sudo k3s ctr images pull ttl.sh/hello-spin:24h
sudo k3s ctr images ls | grep -E "hello-spin|rust-native"
go run . -mode cold -payloadd 104857 -runs 100 -out cold.jsonl
./bench-client -payloadd 104857 -runc-mode cold -out cold-client.jsonl
```