build:
	go build -o ./skopeo-image-push ./

docker-build: 
	docker build -t skopeo-image-push:latest  .

docker-run: 
	docker run -d --name skopeo-image-push -p 8088:8088 skopeo-image-push:latest